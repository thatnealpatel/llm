package yfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func policyProject(home, project string) (ProjectLocation, error) {
	home, err := canonicalHome(home)
	if errors.Is(err, os.ErrNotExist) {
		return ProjectLocation{}, nil
	}
	if err != nil {
		return ProjectLocation{}, err
	}
	s, err := localState(home)
	if errors.Is(err, os.ErrNotExist) {
		return ProjectLocation{}, nil
	}
	if err != nil {
		return ProjectLocation{}, err
	}
	location := ProjectLocation{Enrolled: true}
	if project == "" {
		return location, nil
	}
	name, err := filepath.Rel(home, project)
	if err != nil {
		return location, err
	}
	if mapped, remote := mappedProject(s.Policy, name); mapped != "" {
		location.Directory = filepath.Join(home, mapped)
		location.GerritProject = remote
		return location, nil
	}
	repo, err := backingRepo(project)
	if err != nil {
		return location, err
	}
	if repo != "" {
		for mapped, remote := range s.Policy.Projects {
			source := filepath.Join(home, mapped)
			expected, err := filepath.EvalSymlinks(filepath.Join(workspaceStore(home, source), ".jj", "repo"))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return location, err
			}
			if repo == expected {
				location.Directory = source
				location.GerritProject = remote
				location.Workspace = true
				return location, nil
			}
		}
	}
	return location, nil
}

func projectRoot(project string) (string, error) {
	for dir := project; ; dir = filepath.Dir(dir) {
		for _, marker := range []string{".jj", ".git"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return dir, nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
		if filepath.Dir(dir) == dir {
			return project, nil
		}
	}
}

func backingRepo(project string) (string, error) {
	for dir := project; ; dir = filepath.Dir(dir) {
		marker := filepath.Join(dir, ".jj", "repo")
		info, err := os.Stat(marker)
		if err == nil {
			if info.IsDir() {
				return filepath.EvalSymlinks(marker)
			}
			body, err := os.ReadFile(marker)
			if err != nil {
				return "", err
			}
			repo := strings.TrimSpace(string(body))
			if !filepath.IsAbs(repo) {
				repo = filepath.Join(filepath.Dir(marker), repo)
			}
			return filepath.EvalSymlinks(repo)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// A nested repository must not inherit an
		// enclosing workspace's identity.
		for _, marker := range []string{".jj", ".git"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return "", nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
		if filepath.Dir(dir) == dir {
			return "", nil
		}
	}
}

func canonicalHome(home string) (string, error) {
	home, err := filepath.Abs(home)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(home)
}

func localState(home string) (state, error) {
	fd, err := unix.Open(home, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return state{}, err
	}
	d := disk{home: os.NewFile(uintptr(fd), home)}
	defer d.close()
	d.private, err = openAt(d.home, ".yfs", unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return state{}, err
	}
	var s state
	err = d.load(&s)
	return s, err
}
