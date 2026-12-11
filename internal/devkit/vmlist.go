package devkit

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The states of a device.
const (
	// StateRunning is the state of a device whose air lives.
	StateRunning = "Running"
	// StateStopped is the state of a device whose air has ended.
	StateStopped = "Stopped"
)

// killTimeout is how long the processes of a device have to be gone after
// SIGKILL, which none of them can ignore.
const killTimeout = 5 * time.Second

// Device is one device of a vm directory, as `devkit vm list` prints it.
type Device struct {
	// Index is the device's number, counted from 1, and the name of its
	// directory.
	Index int `json:"index"`
	// DID is the device's id, its machine id, once its serial log names it.
	DID *string `json:"did"`
	// State is StateRunning or StateStopped.
	State string `json:"state"`
	// SSHPort is the port of the machine that reaches the device's SSH.
	SSHPort int `json:"ssh_port"`
	// Log is the path of the device's serial log.
	Log string `json:"log"`
}

// VMList is the devices of vmDir, DefaultVMDir when that is empty, in the
// order of their indexes, and no device where the directory does not exist.
// A device is every directory in it that is named by a number from 1; a
// device runs while its air holds the device's process id file locked; and
// its DID is the one its serial log names last.
func VMList(vmDir string) ([]Device, error) {
	if vmDir == "" {
		vmDir = DefaultVMDir
	}
	indexes, err := deviceIndexes(vmDir)
	if err != nil {
		return nil, err
	}
	// Never nil, so that no device is printed as an empty array.
	devices := make([]Device, 0, len(indexes))
	for _, index := range indexes {
		dir := filepath.Join(vmDir, strconv.Itoa(index))
		d := Device{
			Index:   index,
			State:   StateStopped,
			SSHPort: firstSSHPort + index - 1,
			Log:     filepath.Join(dir, SerialLogFile),
		}
		if p := openRecorded(dir); p != nil {
			if p.running() {
				d.State = StateRunning
			}
			p.close()
		}
		d.DID = lastDID(d.Log)
		devices = append(devices, d)
	}
	return devices, nil
}

// VMDownOptions are the settings of VMDown.
type VMDownOptions struct {
	// VMDir is where the devices' directories are; DefaultVMDir when empty.
	VMDir string
	// TermSeconds is how long a device has to end after SIGTERM before its
	// process group gets SIGKILL; DefaultTermSeconds when zero.
	TermSeconds int
}

// VMDown stops every device of opts.VMDir and deletes the directory with
// every disk, serial log and seed. The process group of a device's air, which
// holds the QEMU air started, gets SIGTERM, and SIGKILL when air has not
// ended opts.TermSeconds later. It waits for a run that holds the directory's
// lock, as a VMUp does until it returns, so that it sees every device of
// that run. A directory that holds no device is not the devices': it deletes
// one that holds nothing, or the lock file alone, and leaves any other as it
// is. It refuses, before any device is signalled, a wait that is not 1 to
// MaxWaitSeconds.
func VMDown(opts VMDownOptions) error {
	vmDir := opts.VMDir
	if vmDir == "" {
		vmDir = DefaultVMDir
	}
	term, err := wait("--term-seconds", opts.TermSeconds, DefaultTermSeconds)
	if err != nil {
		return err
	}
	lock, err := lockToStop(vmDir)
	if err != nil {
		return err
	}
	if lock != nil {
		// Closing the lock file gives the lock up; nothing was written to it.
		defer lock.Close()
	}
	indexes, err := deviceIndexes(vmDir)
	if err != nil {
		return err
	}
	if len(indexes) == 0 {
		return removeEmpty(vmDir, lock != nil)
	}

	var running, killed []*recorded
	for _, index := range indexes {
		p := openRecorded(filepath.Join(vmDir, strconv.Itoa(index)))
		if p == nil {
			continue
		}
		defer p.close()
		p.index = index
		switch {
		case p.pid == 0:
			// The file records no process: there is none to signal.
		case p.running():
			// The lock says that the recorded id is still air's. A signal
			// that reaches no process is no failure: the wait below sees
			// whether the group is gone, which is what counts.
			_ = syscall.Kill(-p.pid, syscall.SIGTERM)
			running = append(running, p)
		case p.orphaned():
			// A group that ended since it was asked for needs no signal.
			_ = syscall.Kill(-p.pid, syscall.SIGKILL)
			killed = append(killed, p)
		}
	}

	// One wait for all devices: every one has had the whole of it by its end.
	deadline := time.Now().Add(term)
	for _, p := range running {
		waitUntil(deadline, func() bool { return !p.running() })
		// Whatever of the group outlived air, or ignored SIGTERM, goes too.
		// The group is signalled the moment air is seen gone, or while air
		// holds the lock, so the id is still that of the device's group. A
		// group that is gone already needs no signal, and one that is not
		// gone after it is reported below.
		_ = syscall.Kill(-p.pid, syscall.SIGKILL)
		killed = append(killed, p)
	}
	deadline = time.Now().Add(killTimeout)
	for _, p := range killed {
		if !waitUntil(deadline, func() bool { return !p.running() && p.groupGone() }) {
			return failure("stop-failed",
				"device %d: the process group %d is still there %s after SIGKILL; %s is left as it is",
				p.index, p.pid, killTimeout, vmDir)
		}
	}

	if err := os.RemoveAll(vmDir); err != nil {
		return failure("delete-failed", "the devices are stopped, but %s cannot be deleted: %v", vmDir, err)
	}
	return nil
}

// lockToStop takes the lock of vmDir for a run that stops its devices, and
// waits for the run that holds it. It returns no lock where there is nothing
// to hold: where the directory does not exist, or holds neither a lock file,
// which every VMUp makes before its first device, nor a device.
func lockToStop(vmDir string) (*os.File, error) {
	path := filepath.Join(vmDir, LockFile)
	for {
		flags := os.O_RDWR
		indexes, err := deviceIndexes(vmDir)
		if err != nil {
			return nil, err
		}
		if len(indexes) > 0 {
			// Devices without a lock file are not a VMUp's of this devkit.
			// They are deleted all the same, and the lock keeps a run that
			// starts devices out of the directory meanwhile.
			flags |= os.O_CREATE
		}
		lock, err := os.OpenFile(path, flags, 0o644)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, failure("unreadable", "the lock %s cannot be opened: %v", path, err)
		}
		if err := flock(lock, syscall.LOCK_EX); err != nil {
			_ = lock.Close() // Nothing was written to it.
			return nil, failure("unreadable", "the lock %s cannot be taken: %v", path, err)
		}
		if isLockOf(lock, vmDir) {
			return lock, nil
		}
		// The run that held the lock deleted the file, as a failed VMUp
		// and another VMDown do: what is there now is asked for anew.
		_ = lock.Close() // Nothing was written to it.
	}
}

// removeEmpty deletes a vmDir that holds nothing, or nothing but the lock
// file when this run holds its lock, and leaves any other as it is.
func removeEmpty(vmDir string, locked bool) error {
	entries, err := os.ReadDir(vmDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return failure("unreadable", "the devices in %s cannot be read: %v", vmDir, err)
	}
	for _, e := range entries {
		// A lock file this run does not hold was made since it asked for
		// one, by a run that starts devices here.
		if e.Name() != LockFile || !locked {
			return nil
		}
	}
	if len(entries) > 0 {
		if err := os.Remove(filepath.Join(vmDir, LockFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return failure("delete-failed", "%s holds no device, but its lock cannot be deleted: %v", vmDir, err)
		}
	}
	// Not a deletion of what the directory holds: a run that starts devices
	// may have made its lock file in it by now, and the directory is then its.
	err = os.Remove(vmDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, os.ErrExist) {
		return failure("delete-failed", "%s holds no device, but cannot be deleted: %v", vmDir, err)
	}
	return nil
}

// deviceIndex is the index of the device whose directory the entry e of a vm
// directory is, and false for an entry that is no device's: a device's
// directory is named by a number from 1, as VMUp names it.
func deviceIndex(e os.DirEntry) (int, bool) {
	index, err := strconv.Atoi(e.Name())
	if err != nil || index < 1 || strconv.Itoa(index) != e.Name() || !e.IsDir() {
		return 0, false
	}
	return index, true
}

// deviceIndexes are the indexes of the devices of vmDir, in ascending order:
// the directories in it that deviceIndex takes for a device's, which leaves
// out the lock file. A vm directory that does not exist has none.
func deviceIndexes(vmDir string) ([]int, error) {
	entries, err := os.ReadDir(vmDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, failure("unreadable", "the devices in %s cannot be read: %v", vmDir, err)
	}
	var indexes []int
	for _, e := range entries {
		if index, ok := deviceIndex(e); ok {
			indexes = append(indexes, index)
		}
	}
	slices.Sort(indexes)
	return indexes, nil
}

// didLine is what the image's console unit writes at every boot, with the
// device's machine id: 32 hexadecimal digits and nothing more.
var didLine = regexp.MustCompile(`fleet-device did=([0-9a-f]{32})\b`)

// lastDID is the DID the serial log at path names last, or nil while it
// names none or does not exist.
func lastDID(path string) *string {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	matches := didLine.FindAllSubmatch(content, -1)
	if len(matches) == 0 {
		return nil
	}
	did := string(matches[len(matches)-1][1])
	return &did
}

// recorded is the process a device's process id file records: the air that
// VMUp started, which leads a process group of its own.
type recorded struct {
	// index is the device's.
	index int
	// file is the open process id file, which air holds locked while it
	// lives.
	file *os.File
	// pid is the recorded process id, also the id of air's process group;
	// zero when the file holds none.
	pid int
}

// openRecorded opens the process id file of the device in dir, or returns
// nil when the device has none.
func openRecorded(dir string) *recorded {
	file, err := os.Open(filepath.Join(dir, PIDFile))
	if err != nil {
		return nil
	}
	p := &recorded{file: file}
	// A process id is short: what follows 32 bytes is none. A file that
	// cannot be read records none, as an empty one: n is 0 then.
	buf := make([]byte, 32)
	n, _ := file.Read(buf)
	// The ids up to 1 are never a device's, and signalling their groups
	// would reach processes that are not the devices'.
	if pid, err := strconv.Atoi(strings.TrimSpace(string(buf[:n]))); err == nil && pid > 1 {
		p.pid = pid
	}
	return p
}

// close closes the file, which was only read: its close loses nothing.
func (p *recorded) close() { _ = p.file.Close() }

// running says whether the recorded air lives: it holds the file locked, so
// a lock that can be had means that it has ended, whatever process has its
// id now.
func (p *recorded) running() bool {
	err := syscall.Flock(int(p.file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(p.file.Fd()), syscall.LOCK_UN)
		return false
	}
	return errors.Is(err, syscall.EWOULDBLOCK)
}

// groupGone says whether no process is left in the recorded process group.
func (p *recorded) groupGone() bool {
	return errors.Is(syscall.Kill(-p.pid, 0), syscall.ESRCH)
}

// orphaned says whether air has ended and left processes of its group, as an
// air that was killed leaves its QEMU. A group whose leader is gone keeps the
// leader's id from being given to another process, so such a group is the
// device's, unless a later process had the id, made a group of its own and
// ended before its children, all since air ended.
func (p *recorded) orphaned() bool {
	return errors.Is(syscall.Kill(p.pid, 0), syscall.ESRCH) && !p.groupGone()
}

// waitUntil asks done until it says yes or the deadline has passed, and
// returns what it said last.
func waitUntil(deadline time.Time, done func() bool) bool {
	for {
		if done() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}
