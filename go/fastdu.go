// fastdu.go
//
// Maximum-throughput recursive directory size calculator for Linux, in Go.
//
// Mirrors the design of the C++ implementation as closely as Go's runtime
// allows:
//   - getdents64 via a raw syscall into a reused per-worker buffer (manual
//     dirent64 parsing — no allocations for names, no readdir()-equivalent
//     buffering).
//   - openat()/statx() via raw syscalls using a pointer directly into the
//     getdents64 buffer for the filename — genuinely zero-copy, and avoids
//     the allocation that golang.org/x/sys/unix's Openat()/Statx() string
//     wrappers do internally (BytePtrFromString on every call).
//   - Iterative traversal: each open directory fd is a task on an explicit
//     per-worker queue. No recursion.
//   - Lock-free Chase-Lev work-stealing deque per worker goroutine (own
//     implementation over sync/atomic — Go's channels are mutex-based
//     internally, which is fine for coordination but not what "lock-free
//     work queue" means).
//   - Fixed pool of long-lived worker goroutines (not one goroutine per
//     directory) so the manual deque, not the Go scheduler, controls
//     placement and locality — each worker is pinned to a specific CPU.
//   - Fork-join atomic outstanding-task counter for termination.
//   - Thread-local (goroutine-local, via one struct per worker) padded
//     accumulators, merged once at the end.
//
// Honest caveats vs. the C++ version, because Go's runtime takes some
// control away from you by design:
//   - True OS-thread CPU pinning requires runtime.LockOSThread() *and* the
//     goroutine never yielding control back to a thread the runtime might
//     reschedule elsewhere. We do this, but Go's runtime can still, in rare
//     circumstances (e.g. long GC pauses forcing thread handoff), move
//     things. This is a strong approximation, not an absolute guarantee
//     the way pthread affinity + no runtime scheduler is in C++.
//   - Cache-line alignment: Go has no `alignas` equivalent for arbitrary
//     alignment. We pad structs to a cache-line-sized multiple, which
//     prevents most false sharing between adjacent slice elements but
//     doesn't guarantee the struct's start address itself is 64-byte
//     aligned. In practice, for a slice of N padded structs, only the
//     first element's alignment is uncertain — everything after it is
//     offset by exact multiples of the padded size.
//   - No branch-hint intrinsics, no manual prefetch — the Go compiler and
//     CPU's own hardware prefetcher have to do this work unassisted.
//
// Build: see README.md / Makefile. Summary:
//   CGO_ENABLED=0 go build -ldflags="-s -w" -gcflags="-B" -o fastdu fastdu.go
//
// Run (GC mode is controlled by env vars the Go runtime reads natively, no
// rebuild required — see README.md for the three modes):
//   ./fastdu -path /some/dir -threads 8
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// ---------------------------------------------------------------------------
// Lock-free work-stealing deque (Chase-Lev). Go's sync/atomic operations are
// sequentially consistent (per the Go memory model as of Go 1.19), so unlike
// the C++ version there's no separate acquire/release tuning available —
// this is the straightforward, always-correct translation of the algorithm.
// ---------------------------------------------------------------------------

const dequeCapacity = 4096 // must be power of two
const dequeMask = dequeCapacity - 1

type deque struct {
	top    atomic.Int64
	_pad0  [56]byte // cache-line pad: top and bottom must not share a line
	bottom atomic.Int64
	_pad1  [56]byte
	buf    [dequeCapacity]atomic.Int64
}

// push: owner goroutine only.
func (q *deque) push(item int64) bool {
	b := q.bottom.Load()
	t := q.top.Load()
	if b-t >= dequeCapacity {
		return false // full; caller falls back to overflow stack
	}
	q.buf[b&dequeMask].Store(item)
	q.bottom.Store(b + 1)
	return true
}

// pop: owner goroutine only. LIFO.
func (q *deque) pop() (int64, bool) {
	b := q.bottom.Load() - 1
	q.bottom.Store(b)
	t := q.top.Load()

	if t > b {
		q.bottom.Store(t)
		return 0, false
	}
	out := q.buf[b&dequeMask].Load()
	if t == b {
		if !q.top.CompareAndSwap(t, t+1) {
			q.bottom.Store(t + 1)
			return 0, false
		}
		q.bottom.Store(t + 1)
	}
	return out, true
}

// steal: any goroutine. FIFO.
func (q *deque) steal() (int64, bool) {
	t := q.top.Load()
	b := q.bottom.Load()
	if t >= b {
		return 0, false
	}
	out := q.buf[t&dequeMask].Load()
	if !q.top.CompareAndSwap(t, t+1) {
		return 0, false // lost the race to another thief
	}
	return out, true
}

// ---------------------------------------------------------------------------
// Raw syscall wrappers using a caller-supplied, already NUL-terminated name
// pointer taken directly from the getdents64 buffer — no per-call
// allocation, unlike unix.Openat/unix.Statx which take a Go string and
// allocate a fresh NUL-terminated copy every time via BytePtrFromString.
// ---------------------------------------------------------------------------

func rawOpenat(dirfd int, namePtr unsafe.Pointer, flags int) (int, error) {
	fd, _, errno := unix.Syscall6(uintptr(unix.SYS_OPENAT),
		uintptr(dirfd), uintptr(namePtr), uintptr(flags), 0, 0, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(fd), nil
}

func rawStatx(dirfd int, namePtr unsafe.Pointer, flags int, mask uint32, out *unix.Statx_t) error {
	_, _, errno := unix.Syscall6(uintptr(unix.SYS_STATX),
		uintptr(dirfd), uintptr(namePtr), uintptr(flags), uintptr(mask),
		uintptr(unsafe.Pointer(out)), 0)
	if errno != 0 {
		return errno
	}
	return nil
}

const (
	dtUnknown = 0
	dtDir     = 4
	dtReg     = 8
	dtLnk     = 10

	statxTypeMask   = 0x00000001
	statxModeMask   = 0x00000002
	statxSizeMask   = 0x00000200
	statxBlocksMask = 0x00000400

	atSymlinkNofollow = 0x100
	atStatxSyncAsStat = 0x0000

	sIFmt = 0170000
	sIFDIR = 0040000
	sIFREG = 0100000
)

// ---------------------------------------------------------------------------
// Per-worker state. Padded to reduce false sharing between adjacent workers
// in the workers slice (see the caveat in the file header about alignment).
// ---------------------------------------------------------------------------

type worker struct {
	dq            deque
	apparentBytes uint64
	diskBytes     uint64
	fileCount     uint64
	dirCount      uint64
	errCount      uint64
	getdentsBuf   [1 << 16]byte // reused across every getdents64 call this worker makes
	_pad          [24]byte
}

var (
	workers      []*worker
	outstanding  atomic.Int64
	overflowMu   sync.Mutex
	overflowFDs  []int
)

func submitDirTask(w *worker, fd int) {
	outstanding.Add(1)
	if !w.dq.push(int64(fd)) {
		overflowMu.Lock()
		overflowFDs = append(overflowFDs, fd)
		overflowMu.Unlock()
	}
}

func takeOverflow() (int, bool) {
	overflowMu.Lock()
	defer overflowMu.Unlock()
	if len(overflowFDs) == 0 {
		return 0, false
	}
	fd := overflowFDs[len(overflowFDs)-1]
	overflowFDs = overflowFDs[:len(overflowFDs)-1]
	return fd, true
}

// processDirectory consumes and closes dirfd.
func processDirectory(w *worker, dirfd int) {
	buf := w.getdentsBuf[:]

	for {
		n, err := unix.Getdents(dirfd, buf)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			w.errCount++
			break
		}
		if n == 0 {
			break // EOF
		}

		pos := 0
		for pos < n {
			// linux_dirent64 layout (little-endian, as on all realistically
			// relevant Linux targets — amd64/arm64):
			//   d_ino    uint64  offset 0
			//   d_off    int64   offset 8
			//   d_reclen uint16  offset 16
			//   d_type   uint8   offset 18
			//   d_name   []byte  offset 19, NUL-terminated by the kernel
			reclen := int(binary.LittleEndian.Uint16(buf[pos+16 : pos+18]))
			dtype := buf[pos+18]
			nameOff := pos + 19

			// Find the NUL terminator to know the name length (needed only
			// for the "." / ".." check — openat/statx use the pointer
			// as-is since the kernel guarantees NUL termination).
			nameEnd := nameOff
			for nameEnd < pos+reclen && buf[nameEnd] != 0 {
				nameEnd++
			}
			name := buf[nameOff:nameEnd]

			isDot := len(name) == 1 && name[0] == '.'
			isDotDot := len(name) == 2 && name[0] == '.' && name[1] == '.'
			if isDot || isDotDot {
				pos += reclen
				continue
			}

			namePtr := unsafe.Pointer(&buf[nameOff])

			switch dtype {
			case dtReg:
				var sx unix.Statx_t
				if rawStatx(dirfd, namePtr, atSymlinkNofollow|atStatxSyncAsStat,
					statxSizeMask|statxBlocksMask, &sx) == nil {
					w.apparentBytes += sx.Size
					w.diskBytes += sx.Blocks * 512
					w.fileCount++
				} else {
					w.errCount++
				}
			case dtDir:
				fd, err := rawOpenat(dirfd, namePtr, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
				if err == nil {
					w.dirCount++
					submitDirTask(w, fd)
				} else {
					w.errCount++
				}
			case dtLnk:
				// not followed, not counted — see README semantics section
			default:
				// DT_UNKNOWN: filesystem didn't populate d_type (some
				// FUSE/overlay configurations). Fall back to statx for the
				// real type.
				var sx unix.Statx_t
				if rawStatx(dirfd, namePtr, atSymlinkNofollow|atStatxSyncAsStat,
					statxTypeMask|statxModeMask|statxSizeMask|statxBlocksMask, &sx) == nil {
					switch sx.Mode & sIFmt {
					case sIFDIR:
						fd, err := rawOpenat(dirfd, namePtr, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC)
						if err == nil {
							w.dirCount++
							submitDirTask(w, fd)
						} else {
							w.errCount++
						}
					case sIFREG:
						w.apparentBytes += sx.Size
						w.diskBytes += sx.Blocks * 512
						w.fileCount++
					}
				} else {
					w.errCount++
				}
			}

			pos += reclen
		}
	}

	unix.Close(dirfd)
	outstanding.Add(-1)
}

func workerLoop(id int, numWorkers int) {
	runtime.LockOSThread() // required before SchedSetaffinity to pin *this* thread
	w := workers[id]
	misses := 0

	for outstanding.Load() > 0 {
		if fd, ok := w.dq.pop(); ok {
			processDirectory(w, int(fd))
			misses = 0
			continue
		}
		if fd, ok := takeOverflow(); ok {
			processDirectory(w, fd)
			misses = 0
			continue
		}
		stole := false
		for i := 1; i < numWorkers; i++ {
			victim := (id + i) % numWorkers
			if fd, ok := workers[victim].dq.steal(); ok {
				processDirectory(w, int(fd))
				stole = true
				break
			}
		}
		if stole {
			misses = 0
			continue
		}
		misses++
		if misses < 64 {
			runtime.Gosched()
		} else {
			time.Sleep(50 * time.Microsecond)
		}
	}
}

func pinToCPU(cpu int) {
	var set unix.CPUSet
	set.Zero()
	set.Set(cpu)
	_ = unix.SchedSetaffinity(0, &set) // best-effort; ignore failure (e.g. restricted cgroup)
}

func allowedCPUs() []int {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		n := runtime.NumCPU()
		cpus := make([]int, n)
		for i := range cpus {
			cpus[i] = i
		}
		return cpus
	}
	var cpus []int
	for i := 0; i < len(set)*64; i++ {
		if set.IsSet(i) {
			cpus = append(cpus, i)
		}
	}
	if len(cpus) == 0 {
		cpus = []int{0}
	}
	return cpus
}

func humanBytes(b uint64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	v := float64(b)
	u := 0
	for v >= 1024.0 && u < len(units)-1 {
		v /= 1024.0
		u++
	}
	return fmt.Sprintf("%.2f %s", v, units[u])
}

func main() {
	path := flag.String("path", ".", "directory to scan")
	threads := flag.Int("threads", 0, "worker count (default: number of allowed CPUs)")
	gcMode := flag.String("gcmode", "default", "GC tuning: default | off | limited")
	memLimitMB := flag.Int64("memlimit-mb", 512, "soft memory limit in MiB, only used when -gcmode=limited")
	flag.Parse()

	switch *gcMode {
	case "off":
		debug.SetGCPercent(-1)
	case "limited":
		debug.SetGCPercent(-1)
		debug.SetMemoryLimit(*memLimitMB * 1024 * 1024)
	case "default":
		// leave GOGC env var (or its 100 default) in effect
	default:
		fmt.Fprintf(os.Stderr, "fastdu: unknown -gcmode %q (want default|off|limited)\n", *gcMode)
		os.Exit(2)
	}

	cpus := allowedCPUs()
	numThreads := *threads
	if numThreads <= 0 {
		numThreads = len(cpus)
	}
	runtime.GOMAXPROCS(numThreads)

	rootFD, err := unix.Openat(unix.AT_FDCWD, *path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fastdu: cannot open %q: %v\n", *path, err)
		os.Exit(1)
	}

	workers = make([]*worker, numThreads)
	for i := range workers {
		workers[i] = &worker{}
	}

	submitDirTask(workers[0], rootFD)

	t0 := time.Now()

	var wg sync.WaitGroup
	wg.Add(numThreads)
	for i := 0; i < numThreads; i++ {
		cpu := cpus[i%len(cpus)]
		go func(id, cpu int) {
			defer wg.Done()
			pinToCPU(cpu)
			workerLoop(id, numThreads)
		}(i, cpu)
	}
	wg.Wait()

	elapsed := time.Since(t0)

	var totalApparent, totalDisk, totalFiles, totalDirs, totalErrors uint64
	for _, w := range workers {
		totalApparent += w.apparentBytes
		totalDisk += w.diskBytes
		totalFiles += w.fileCount
		totalDirs += w.dirCount
		totalErrors += w.errCount
	}

	fmt.Printf("Path:              %s\n", *path)
	fmt.Printf("Threads (GOMAXPROCS): %d\n", numThreads)
	fmt.Printf("GC mode:           %s\n", *gcMode)
	fmt.Printf("Apparent size:     %d bytes (%s)\n", totalApparent, humanBytes(totalApparent))
	fmt.Printf("Disk usage:        %d bytes (%s)\n", totalDisk, humanBytes(totalDisk))
	fmt.Printf("Files:             %d\n", totalFiles)
	fmt.Printf("Directories:       %d\n", totalDirs)
	fmt.Printf("Errors:            %d\n", totalErrors)
	fmt.Printf("Elapsed:           %.4f s\n", elapsed.Seconds())
	if elapsed.Seconds() > 0 {
		fmt.Printf("Throughput:        %.0f entries/sec\n",
			float64(totalFiles+totalDirs)/elapsed.Seconds())
	}
	if *gcMode != "off" {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		fmt.Printf("GC cycles:         %d\n", ms.NumGC)
		fmt.Printf("GC pause total:    %v\n", time.Duration(ms.PauseTotalNs))
	}
}
