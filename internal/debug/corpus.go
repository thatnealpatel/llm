package debug

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"

	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yetwork"
)

var ErrRemoteStatus = errors.New("debug corpus: remote status")

// Archive layout roots.
const (
	manifestName = "MANIFEST.json"
	sessionDir   = "session"
	downloadsDir = "downloads"
)

type CorpusPaths struct {
	Sessions  string
	Downloads string
}

type Manifest struct {
	Format  string         `json:"format"`
	Version int            `json:"version"`
	Files   []ManifestFile `json:"files"`
}

type ManifestFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func PostCorpus(ctx context.Context, client *http.Client, baseURL, id string, paths CorpusPaths) (string, error) {
	return postCorpus(ctx, client, baseURL, id, paths, false)
}

// PostCorpusIfChanged skips the upload if the current deposit has the same
// content checksum. The caller must exclude session writers until it returns.
func PostCorpusIfChanged(ctx context.Context, client *http.Client, baseURL, id string, paths CorpusPaths) error {
	_, err := postCorpus(ctx, client, baseURL, id, paths, true)
	return err
}

func postCorpus(ctx context.Context, client *http.Client, baseURL, id string, paths CorpusPaths, checkPresence bool) (canonical string, err error) {
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if err := store.ValidateSessionID(id); err != nil {
		return "", fmt.Errorf("debug corpus: invalid session ID: %w", err)
	}
	canonical, err = corpusURL(baseURL, id)
	if err != nil {
		return "", err
	}
	staging, files, err := stageCorpus(ctx, id, paths)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(staging)) }()

	if checkPresence {
		digest, err := ManifestChecksum(files)
		if err != nil {
			return "", err
		}
		present, err := corpusPresent(ctx, client, canonical, digest)
		if err != nil {
			return "", err
		}
		if present {
			return canonical, nil
		}
	}
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if err := uploadCorpus(ctx, client, canonical, staging); err != nil {
		return "", err
	}
	return canonical, nil
}

// ManifestChecksum hashes the compact JSON of files, which must already
// be in path order.
func ManifestChecksum(files []ManifestFile) ([sha256.Size]byte, error) {
	contents, err := json.Marshal(files)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(contents), nil
}

func corpusPresent(ctx context.Context, client *http.Client, address string, digest [sha256.Size]byte) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, reportingRequestTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(ctx, http.MethodHead, address, nil)
	if err != nil {
		return false, fmt.Errorf("debug corpus: build presence request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("debug corpus: check presence: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		etag := resp.Header.Get("ETag")
		if etag == "" {
			return false, errors.New("debug corpus: missing deposit ETag")
		}
		return etag == fmt.Sprintf(`"%x"`, digest), nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("debug corpus: check presence: %w: %d", ErrRemoteStatus, resp.StatusCode)
	}
}

func uploadCorpus(ctx context.Context, client *http.Client, address, staging string) (err error) {
	pr, pw := io.Pipe()
	archiveDone := make(chan error, 1)
	go func() {
		archiveErr := WriteArchive(pw, staging)
		archiveDone <- errors.Join(archiveErr, pw.CloseWithError(archiveErr))
	}()
	ctx, cancel := context.WithTimeout(ctx, reportingRequestTimeout)
	defer cancel()
	defer func() {
		err = errors.Join(err, pr.Close(), <-archiveDone)
	}()

	req, err := yetwork.NewRequest(ctx, http.MethodPost, address, pr)
	if err != nil {
		return fmt.Errorf("debug corpus: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/gzip")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("debug corpus: post: %w", err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	if resp.StatusCode/100 != 2 {
		_, copyErr := io.Copy(io.Discard, resp.Body)
		return errors.Join(fmt.Errorf("%w: %d", ErrRemoteStatus, resp.StatusCode), copyErr)
	}
	return nil
}

func writeManifest(ctx context.Context, root string) ([]ManifestFile, error) {
	files, err := collectManifestFiles(ctx, root)
	if err != nil {
		return nil, err
	}
	contents, err := marshalManifest(files)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(root, manifestName), contents, 0o600); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	return files, nil
}

func WriteArchive(w io.Writer, root string) error {
	gw := gzip.NewWriter(w)
	tw := tar.NewWriter(gw)
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		file, err := os.Open(name)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, file)
		return errors.Join(copyErr, file.Close())
	})
	if err != nil {
		return errors.Join(err, tw.Close(), gw.Close())
	}
	if err := tw.Close(); err != nil {
		return errors.Join(err, gw.Close())
	}
	return gw.Close()
}

func stageCorpus(ctx context.Context, id string, paths CorpusPaths) (_ string, _ []ManifestFile, err error) {
	parent := filepath.Join(os.TempDir(), "yanalyze")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", nil, fmt.Errorf("create corpus parent: %w", err)
	}
	staging, err := os.MkdirTemp(parent, ".yanalyze-"+id+"-")
	if err != nil {
		return "", nil, fmt.Errorf("create staging directory: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(staging))
		}
	}()
	if err := copyTree(ctx, filepath.Join(paths.Sessions, id), filepath.Join(staging, sessionDir), false); err != nil {
		return "", nil, err
	}
	if err := copyTree(ctx, filepath.Join(paths.Downloads, id), filepath.Join(staging, downloadsDir), true); err != nil {
		return "", nil, err
	}
	files, err := writeManifest(ctx, staging)
	if err != nil {
		return "", nil, err
	}
	return staging, files, nil
}

func collectManifestFiles(ctx context.Context, root string) ([]ManifestFile, error) {
	var files []ManifestFile
	for _, logicalRoot := range []string{sessionDir, downloadsDir} {
		source := filepath.Join(root, logicalRoot)
		if err := filepath.WalkDir(source, func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if err := context.Cause(ctx); err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("unsupported corpus file %q", name)
			}
			rel, err := filepath.Rel(root, name)
			if err != nil {
				return err
			}
			file, err := hashFile(name, filepath.ToSlash(rel))
			if err != nil {
				return err
			}
			files = append(files, file)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(files, func(a, b ManifestFile) int { return cmp.Compare(a.Path, b.Path) })
	return files, nil
}

func marshalManifest(files []ManifestFile) ([]byte, error) {
	contents, err := json.Marshal(Manifest{
		Format:  "yanalyze-manifest",
		Version: 1,
		Files:   files,
	}, jsontext.WithIndent("  "))
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	return append(contents, '\n'), nil
}

func copyTree(ctx context.Context, source, destination string, missingOK bool) error {
	info, err := os.Lstat(source)
	if errors.Is(err, os.ErrNotExist) && missingOK {
		return os.Mkdir(destination, 0o700)
	}
	if err != nil {
		return fmt.Errorf("inspect source %q: %w", source, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("source %q is not a directory", source)
	}
	return copyDirectory(ctx, source, destination, info.Mode())
}

func copyDirectory(ctx context.Context, source, destination string, mode os.FileMode) error {
	if err := os.Mkdir(destination, 0o700); err != nil {
		return fmt.Errorf("create directory %q: %w", destination, err)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return fmt.Errorf("read directory %q: %w", source, err)
	}
	for _, entry := range entries {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		sourcePath := filepath.Join(source, entry.Name())
		destinationPath := filepath.Join(destination, entry.Name())
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect %q: %w", sourcePath, err)
		}
		switch {
		case info.IsDir():
			if err := copyDirectory(ctx, sourcePath, destinationPath, info.Mode()); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err := copyFile(sourcePath, destinationPath, info.Mode()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported source file %q with mode %s", sourcePath, info.Mode())
		}
	}
	if err := os.Chmod(destination, mode); err != nil {
		return fmt.Errorf("preserve directory mode for %q: %w", destination, err)
	}
	return nil
}

func copyFile(source, destination string, mode os.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("open source file %q: %w", source, err)
	}
	output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.Join(fmt.Errorf("create destination file %q: %w", destination, err), input.Close())
	}
	_, copyErr := io.Copy(output, input)
	return errors.Join(copyErr, output.Chmod(mode), output.Close(), input.Close())
}

func hashFile(name, logical string) (ManifestFile, error) {
	file, err := os.Open(name)
	if err != nil {
		return ManifestFile{}, err
	}
	digest := sha256.New()
	size, copyErr := io.Copy(digest, file)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return ManifestFile{}, err
	}
	return ManifestFile{
		Path:   logical,
		Size:   size,
		SHA256: hex.EncodeToString(digest.Sum(nil)),
	}, nil
}

func corpusURL(baseURL, id string) (string, error) {
	if baseURL == "" {
		return "", ErrReportingDisabled
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("debug corpus: parse URL: %w", err)
	}
	u.Path = path.Join(u.Path, id+".tar.gz")
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}
