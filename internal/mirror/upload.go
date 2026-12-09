package mirror

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/semver"
)

const modulePath = "patel.codes/llm"

var (
	ErrInvalidRelease  = errors.New("invalid Yah release")
	ErrReleaseConflict = errors.New("Yah release version already has different artifacts")
)

type Upload struct {
	Version string `json:"version"`
	Info    []byte `json:"info"`
	Mod     []byte `json:"mod"`
	Zip     []byte `json:"zip"`
}

func UploadHandler(root string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var upload Upload
		if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 128<<20), &upload); err != nil {
			http.Error(w, "invalid upload", http.StatusBadRequest)
			return
		}
		if err := Install(root, upload); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

func Install(root string, upload Upload) error {
	if !semver.IsValid(upload.Version) || semver.Canonical(upload.Version) != upload.Version || len(upload.Info) == 0 || len(upload.Mod) == 0 || len(upload.Zip) == 0 {
		return fmt.Errorf("%w: upload", ErrInvalidRelease)
	}
	moduleRoot := filepath.Join(root, filepath.FromSlash(modulePath))
	versionRoot := filepath.Join(moduleRoot, "@v")
	if err := os.MkdirAll(versionRoot, 0o755); err != nil {
		return fmt.Errorf("create release directory: %w", err)
	}
	artifacts := map[string][]byte{upload.Version + ".info": upload.Info, upload.Version + ".mod": upload.Mod, upload.Version + ".zip": upload.Zip}
	for name, data := range artifacts {
		existing, err := os.ReadFile(filepath.Join(versionRoot, name))
		if err == nil && !bytes.Equal(existing, data) {
			return fmt.Errorf("%w: %s", ErrReleaseConflict, name)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	for name, data := range artifacts {
		path := filepath.Join(versionRoot, name)
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			if err := writeFile(path, data); err != nil {
				return err
			}
		}
	}
	versions, err := readVersions(filepath.Join(versionRoot, "list"))
	if err != nil {
		return err
	}
	if !slices.Contains(versions, upload.Version) {
		versions = append(versions, upload.Version)
	}
	slices.SortFunc(versions, semver.Compare)
	if err := writeFile(filepath.Join(versionRoot, "list"), []byte(strings.Join(versions, "\n")+"\n")); err != nil {
		return err
	}
	latest, err := os.ReadFile(filepath.Join(versionRoot, versions[len(versions)-1]+".info"))
	if err != nil {
		return err
	}
	return writeFile(filepath.Join(moduleRoot, "@latest"), latest)
}

func readVersions(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read release list: %w", err)
	}
	var versions []string
	for _, version := range strings.Fields(string(data)) {
		if !semver.IsValid(version) {
			return nil, fmt.Errorf("%w: stored version %q", ErrInvalidRelease, version)
		}
		versions = append(versions, version)
	}
	return versions, nil
}

func writeFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".release-*")
	if err != nil {
		return fmt.Errorf("stage %s: %w", filepath.Base(path), err)
	}
	staged := file.Name()
	defer os.Remove(staged)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	if err := file.Chmod(0o644); err != nil {
		file.Close()
		return fmt.Errorf("chmod %s: %w", filepath.Base(path), err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s: %w", filepath.Base(path), err)
	}
	if err := os.Rename(staged, path); err != nil {
		return fmt.Errorf("publish %s: %w", filepath.Base(path), err)
	}
	return nil
}
