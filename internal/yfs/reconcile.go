package yfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

func (r *Replica) replay(ctx context.Context, base string, p policy, tree treeScan) error {
	after := r.state.Cursor
	if p.Epoch != r.state.Policy.Epoch {
		after = ""
	}
	for {
		endpoint := base + "snapshot"
		if after != "" {
			endpoint = base + "changes?after=" + url.QueryEscape(after)
		}
		var page page
		err := metadata(ctx, r.client, endpoint, &page)
		if after != "" && httpStatus(err) == http.StatusConflict {
			after = ""
			continue
		}
		if err != nil {
			return err
		}
		// A restart between policy and discovery can serve
		// a snapshot of a different epoch, whose omissions
		// say nothing about this policy.
		if !strings.HasPrefix(page.Cursor, p.Epoch+":") {
			return ErrProtocol
		}
		if err := r.applyPage(ctx, base, p, tree, page, after == ""); err != nil {
			return errors.Join(err, r.disk.save(&r.state))
		}
		if after == "" || page.Cursor != r.state.Cursor || !maps.Equal(p.Projects, r.state.Policy.Projects) {
			next := r.state
			next.Cursor = page.Cursor
			next.Policy = p
			if err := r.disk.save(&next); err != nil {
				return err
			}
			r.state = next
		}
		if !page.More {
			return nil
		}
		after = page.Cursor
	}
}

func (r *Replica) applyPage(ctx context.Context, base string, p policy, tree treeScan, page page, snapshot bool) error {
	if snapshot {
		present := make(map[string]bool, len(page.Entries))
		for _, e := range page.Entries {
			present[e.Path] = true
		}
		var missing []string
		for name, rec := range r.state.Files {
			if rec.Fingerprint == (fingerprint{}) || present[name] || !p.unmanaged(name, false) {
				continue
			}
			missing = append(missing, name)
		}
		for _, name := range missing {
			if err := r.apply(ctx, base, p, tree, entry{Path: name, Deleted: true}); err != nil {
				return err
			}
		}
	}
	for _, e := range page.Entries {
		if err := e.validate(p); err != nil {
			return err
		}
		if err := r.apply(ctx, base, p, tree, e); err != nil {
			return err
		}
	}
	return nil
}

func (r *Replica) apply(ctx context.Context, base string, p policy, tree treeScan, e entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !p.unmanaged(e.Path, false) {
		return nil
	}
	old := r.state.Files[e.Path]
	if e.Seq != 0 && old.Epoch == p.Epoch && old.Seq >= e.Seq {
		return nil
	}
	if tree.blocked(e.Path) {
		return nil
	}
	want, err := r.receive(ctx, base, p, tree, e, old.Fingerprint)
	if shapeConflict(err) || errors.Is(err, errUnsupported) || errors.Is(err, errChanged) || errors.Is(err, os.ErrPermission) {
		r.skip(tree, e.Path, err)
		return nil
	}
	if err != nil {
		return err
	}
	r.state.Files[e.Path] = record{
		Fingerprint: want,
		Epoch:       p.Epoch,
		Seq:         e.Seq,
	}
	return nil
}

func (r *Replica) receive(ctx context.Context, base string, p policy, tree treeScan, e entry, old fingerprint) (fingerprint, error) {
	var want fingerprint
	dir, leaf, err := r.disk.parent(e.Path, !e.Deleted)
	if e.Deleted && (errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENOTDIR)) {
		delete(tree.files, e.Path)
		return want, nil
	}
	if err != nil {
		return want, err
	}
	defer dir.Close()
	if !e.Deleted {
		temp := ".yfs-" + uuid.NewString() + ".swp"
		f, err := openAt(dir, temp, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY, 0o600)
		if err != nil {
			return want, err
		}
		defer unix.Unlinkat(int(dir.Fd()), temp, 0)
		want, err = r.download(ctx, base, p.Epoch, e, f)
		if err == nil {
			err = f.Chmod(os.FileMode(e.Mode))
		}
		if err == nil {
			err = f.Sync()
		}
		if err := errors.Join(err, f.Close()); err != nil {
			return want, err
		}
		return want, r.install(ctx, p, tree, e.Path, dir, leaf, temp, old, want)
	}
	return want, r.install(ctx, p, tree, e.Path, dir, leaf, "", old, want)
}

func (r *Replica) download(ctx context.Context, base, epoch string, e entry, dst io.Writer) (_ fingerprint, err error) {
	start := time.Now()
	defer func() {
		if !errors.Is(err, os.ErrPermission) {
			r.transfer("down", e.Path, e.Size, start, err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, transferLimit(e.Size))
	defer cancel()
	endpoint := fileURL(base, e.Path) + "&rev=" + url.QueryEscape(epoch+":"+strconv.FormatInt(e.Seq, 10))
	resp, err := request(ctx, r.client, http.MethodGet, endpoint, nil, 0)
	if err != nil {
		return fingerprint{}, err
	}
	defer resp.Body.Close()
	if resp.ContentLength != e.Size || resp.Header.Get("X-Yfs-Mode") != strconv.FormatUint(uint64(e.Mode), 8) {
		return fingerprint{}, ErrProtocol
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), resp.Body)
	if err != nil {
		return fingerprint{}, err
	}
	if n != e.Size {
		return fingerprint{}, io.ErrUnexpectedEOF
	}
	return fingerprint{
		Hash: hex.EncodeToString(hash.Sum(nil)),
		Mode: e.Mode,
	}, nil
}

func (r *Replica) install(ctx context.Context, p policy, tree treeScan, name string, dir *os.File, leaf, temp string, old, want fingerprint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := r.fingerprint(ctx, dir, leaf, name)
	if err != nil {
		return err
	}
	switch {
	case current == want:
		// Do not detach open descriptors for identical
		// content and mode.
	case p.unmanaged(name, true) && current != old:
		r.logger.Warn("YFS preserving divergent local file", "path", name)
	default:
		if temp == "" {
			if err := unix.Unlinkat(int(dir.Fd()), leaf, 0); err != nil {
				return err
			}
		} else if err := unix.Renameat(int(dir.Fd()), temp, int(dir.Fd()), leaf); err != nil {
			return err
		}
		delete(r.cache, name)
		current = want
	}
	if current == want {
		if err := dir.Sync(); err != nil {
			return err
		}
		if old != (fingerprint{}) && temp == "" {
			if err := r.disk.prune(name); err != nil {
				return err
			}
		}
	}
	// Keep the scan aligned with what is
	// actually on disk, not just what was
	// replayed. A divergent writable file
	// is sent against the new record.
	if current == (fingerprint{}) {
		delete(tree.files, name)
	} else {
		tree.files[name] = current
	}
	return nil
}

func (r *Replica) sendDiff(ctx context.Context, base string, tree treeScan) error {
	p := r.state.Policy
	var deletes, writes []string
	for name, old := range r.state.Files {
		if _, present := tree.files[name]; !present && old.Fingerprint != (fingerprint{}) && p.unmanaged(name, true) && !tree.blocked(name) {
			deletes = append(deletes, name)
		}
	}
	for name, fp := range tree.files {
		if fp != r.state.Files[name].Fingerprint && p.unmanaged(name, true) && !tree.blocked(name) {
			writes = append(writes, name)
		}
	}
	// Deleting old exact keys first permits
	// file/directory transitions.
	slices.Sort(deletes)
	slices.Sort(writes)
	var (
		sent    bool
		sendErr error
	)
	for _, name := range append(deletes, writes...) {
		if tree.blocked(name) {
			continue
		}
		ack, err := r.send(ctx, base, name, tree.files[name])
		if sendRejected(err) || shapeConflict(err) || errors.Is(err, errChanged) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
			r.skip(tree, name, err)
			continue
		}
		if err != nil {
			sendErr = err
			break
		}
		ack.Epoch = p.Epoch
		r.state.Files[name] = ack
		sent = true
	}
	if sent {
		return errors.Join(sendErr, r.disk.save(&r.state))
	}
	return sendErr
}

func sendRejected(err error) bool {
	status := httpStatus(err)
	return status >= 400 && status < 500
}

func (r *Replica) send(ctx context.Context, base, name string, fp fingerprint) (_ record, err error) {
	method := http.MethodDelete
	endpoint := fileURL(base, name)
	var (
		size int64
		body io.Reader
		mu   sync.Mutex
	)
	hash := sha256.New()
	if fp != (fingerprint{}) {
		method = http.MethodPut
		endpoint += "&mode=" + strconv.FormatUint(uint64(fp.Mode), 8)
		dir, leaf, err := r.disk.parent(name, false)
		if err != nil {
			return record{}, err
		}
		defer dir.Close()
		f, err := openAt(dir, leaf, unix.O_RDONLY, 0)
		if err != nil {
			return record{}, err
		}
		defer f.Close()
		var stat unix.Stat_t
		if err := unix.Fstat(int(f.Fd()), &stat); err != nil {
			return record{}, err
		}
		if r.cache[name].stamp != fileStamp(stat) {
			return record{}, errChanged
		}
		size = stat.Size
		stream := io.TeeReader(io.LimitReader(f, size), hash)
		body = readFunc(func(buf []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return stream.Read(buf)
		})
	}
	start := time.Now()
	defer func() {
		if !sendRejected(err) && !errors.Is(err, os.ErrPermission) {
			r.transfer("up", name, size, start, err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, transferLimit(size))
	defer cancel()
	resp, err := request(ctx, r.client, method, endpoint, body, size)
	if err != nil {
		return record{}, err
	}
	defer resp.Body.Close()
	var ack struct {
		Seq int64 `json:"seq"`
	}
	if err := json.UnmarshalRead(resp.Body, &ack); err != nil {
		return record{}, err
	}
	if fp != (fingerprint{}) {
		// Record the streamed bytes, not the
		// earlier scan: edits can overlap PUT.
		mu.Lock()
		fp.Hash = hex.EncodeToString(hash.Sum(nil))
		mu.Unlock()
	}
	return record{
		Fingerprint: fp,
		Seq:         ack.Seq,
	}, nil
}

func (r *Replica) transfer(direction, name string, bytes int64, start time.Time, err error) {
	outcome := "ok"
	if err != nil {
		outcome = "error"
	}
	r.logger.Info("YFS transfer", "direction", direction, "path", name, "bytes", bytes, "duration", time.Since(start), "outcome", outcome, "err", err)
}
