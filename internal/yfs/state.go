package yfs

import (
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

type state struct {
	Node   string            `json:"node"`
	Policy policy            `json:"policy"`
	Cursor string            `json:"cursor"`
	Files  map[string]record `json:"files"`
}

type record struct {
	Fingerprint fingerprint `json:"fingerprint"`
	Epoch       string      `json:"epoch"`
	Seq         int64       `json:"seq"`
}

type fingerprint struct {
	Hash string `json:"hash"`
	Mode uint32 `json:"mode"`
}

func (d *disk) load(s *state) error {
	f, err := openAt(d.private, "state.json", unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.UnmarshalRead(f, s)
}

func (r *Replica) forgetManaged(p policy) error {
	changed := false
	for name := range r.state.Files {
		if mapped, _ := mappedProject(p, name); mapped != "" {
			delete(r.state.Files, name)
			changed = true
		}
	}
	for name := range r.cache {
		if mapped, _ := mappedProject(p, name); mapped != "" {
			delete(r.cache, name)
		}
	}
	for name := range r.reported {
		if mapped, _ := mappedProject(p, name); mapped != "" {
			delete(r.reported, name)
		}
	}
	if changed {
		return r.disk.save(&r.state)
	}
	return nil
}

func (d *disk) save(s *state) error {
	name := uuid.NewString()
	f, err := openAt(d.private, name, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer unix.Unlinkat(int(d.private.Fd()), name, 0)
	defer f.Close()
	if err := json.MarshalWrite(f, s); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := unix.Renameat(int(d.private.Fd()), name, int(d.private.Fd()), "state.json"); err != nil {
		return err
	}
	return d.private.Sync()
}

func (d *disk) lock() (*os.File, error) {
	f, err := openAt(d.private, "lock", unix.O_CREAT|unix.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type disk struct {
	home      *os.File
	private   *os.File
	directory string
}

func openDisk(home string) (*disk, error) {
	fd, err := unix.Open(home, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	d := &disk{
		home:      os.NewFile(uintptr(fd), home),
		directory: filepath.Join(home, ".yfs"),
	}
	d.private, err = privateDir(d.home, ".yfs")
	if err != nil {
		d.close()
		return nil, err
	}
	return d, nil
}

func privateDir(parent *os.File, name string) (*os.File, error) {
	if err := unix.Mkdirat(int(parent.Fd()), name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return nil, err
	}
	if err := parent.Sync(); err != nil {
		return nil, err
	}
	return openAt(parent, name, unix.O_DIRECTORY|unix.O_RDONLY, 0)
}

func openAt(parent *os.File, name string, flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, mode)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func (d *disk) close() error {
	var errs []error
	if d.private != nil {
		errs = append(errs, d.private.Close())
	}
	if d.home != nil {
		errs = append(errs, d.home.Close())
	}
	return errors.Join(errs...)
}
