package supermarket

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/llm"
	sessionstore "patel.codes/llm/internal/store"
)

const (
	depositID      = "0196f83f-0f7b-7cc7-9d5f-8f860fc73a20"
	otherDepositID = "0196f83f-0f7b-7cc7-9d5f-8f860fc73a21"
)

func depositMux(t *testing.T) (*handlers, *http.ServeMux) {
	t.Helper()
	h, mux, _ := testHandlers(t)
	return h, mux
}

func publishDeposit(t *testing.T, h *handlers, files map[string]string) {
	t.Helper()
	if err := h.store.PublishDebug(t.Context(), depositID, bytes.NewReader(depositArchive(t, files)), h.maxDebugBody); err != nil {
		t.Fatalf("PublishDebug: %v", err)
	}
}

func depositArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	manifest := debug.Manifest{Format: "yanalyze-manifest", Version: 1}
	entries := make(map[string]string, len(files)+1)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		contents := files[name]
		entries[name] = contents
		manifest.Files = append(manifest.Files, debug.ManifestFile{
			Path: name, Size: int64(len(contents)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(contents))),
		})
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	entries["MANIFEST.json"] = string(data) + "\n"
	return rawDepositArchive(t, entries)
}

func rawDepositArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0o600,
			Size: int64(len(content)),
		}); err != nil {
			t.Fatalf("write header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write content: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func get(t *testing.T, mux *http.ServeMux, target string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
	return recorder
}

func postDebug(t *testing.T, mux *http.ServeMux, path string, body []byte, want int) {
	t.Helper()
	recorder := httptest.NewRecorder()
	mux.ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, bytes.NewReader(body)))
	if recorder.Code != want {
		t.Errorf("POST %s = %d (%s), want %d", path, recorder.Code, recorder.Body, want)
	}
}

func listDeposits(t *testing.T, mux *http.ServeMux, query string) []debugDeposit {
	t.Helper()
	response := get(t, mux, "/debug/sessions"+query)
	if response.Code != http.StatusOK {
		t.Fatalf("list %s: status %d (%s)", query, response.Code, response.Body)
	}
	var page []debugDeposit
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode list %s: %v (body %s)", query, err, response.Body)
	}
	if page == nil {
		t.Fatalf("list %s = null, want JSON array", query)
	}
	return page
}

func TestUnchangedCorpusAfterFinalDeposit(t *testing.T) {
	_, mux := depositMux(t)
	t.Setenv("TMPDIR", t.TempDir())
	paths := debug.CorpusPaths{Sessions: t.TempDir(), Downloads: t.TempDir()}
	dir := filepath.Join(paths.Sessions, depositID)
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o700); err != nil {
		t.Fatalf("mkdir logs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.jsonl"), []byte("{\"seq\":1}\n"), 0o600); err != nil {
		t.Fatalf("write main journal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logs", "local<&>.txt"), []byte("yah: terminating\n"), 0o600); err != nil {
		t.Fatalf("write final log: %v", err)
	}

	var (
		mu      sync.Mutex
		methods []string
	)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	server.Start()
	base := server.URL + "/debug"
	if _, err := debug.PostCorpus(t.Context(), server.Client(), base, depositID, paths); err != nil {
		t.Fatalf("deposit final corpus: %v", err)
	}
	if err := debug.PostCorpusIfChanged(t.Context(), server.Client(), base, depositID, paths); err != nil {
		t.Errorf("probe final corpus: %v", err)
	}
	server.Close()
	if got, want := methods, []string{http.MethodPost, http.MethodHead}; !slices.Equal(got, want) {
		t.Errorf("requests = %v, want %v", got, want)
	}
}

func TestServeDebugSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, mux := depositMux(t)
		a := "/debug/" + depositID + ".tar.gz"
		b := "/debug/" + otherDepositID + ".tar.gz"
		original := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":1}\n"})
		replacement := depositArchive(t, map[string]string{
			"session/main.jsonl":     "{\"seq\":2}\n",
			"session/agents/a.jsonl": "{\"seq\":1}\n",
		})
		postDebug(t, mux, a, original, http.StatusNoContent)
		postDebug(t, mux, b, original, http.StatusNoContent)
		time.Sleep(time.Second)
		uploaded := time.Now().UnixMilli()
		postDebug(t, mux, a, replacement, http.StatusNoContent)
		postDebug(t, mux, a, original, http.StatusConflict)
		postDebug(t, mux, a, []byte("not a corpus"), http.StatusBadRequest)

		page := listDeposits(t, mux, "")
		if len(page) != 2 || page[0].SessionID != otherDepositID || page[0].Seq != 2 || page[1].SessionID != depositID || page[1].Seq != 3 {
			t.Fatalf("current listing = %+v, want B@2 then A@3", page)
		}
		if page[0].MainSeq != 1 || page[0].UncompressedAgentFileBytes != 0 || page[1].MainSeq != 2 || page[1].UncompressedAgentFileBytes != int64(len("{\"seq\":1}\n")) {
			t.Errorf("current listing has incorrect journal or agent file metadata: %+v", page)
		}
		if got := listDeposits(t, mux, "?after=0&limit=1"); !slices.Equal(got, page[:1]) {
			t.Errorf("first page = %+v, want %+v", got, page[:1])
		}
		if got := listDeposits(t, mux, "?after=2&limit=1"); !slices.Equal(got, page[1:]) {
			t.Errorf("next page = %+v, want %+v", got, page[1:])
		}
		if got := listDeposits(t, mux, "?after=3"); len(got) != 0 {
			t.Errorf("after final sequence = %+v, want empty", got)
		}

		pinned := get(t, mux, a+"?seq=3")
		if pinned.Code != http.StatusOK || !bytes.Equal(pinned.Body.Bytes(), replacement) {
			t.Errorf("pinned A@3 = %d, matches replacement: %t", pinned.Code, bytes.Equal(pinned.Body.Bytes(), replacement))
		}
		manifest := get(t, mux, "/debug/"+depositID+"/manifest")
		var m debug.Manifest
		if manifest.Code != http.StatusOK || json.Unmarshal(manifest.Body.Bytes(), &m) != nil || len(m.Files) != 2 {
			t.Fatalf("unexpected manifest: %d %s", manifest.Code, manifest.Body)
		}
		checksumInput, err := json.Marshal(m.Files)
		if err != nil {
			t.Fatal(err)
		}
		wantChecksum := fmt.Sprintf("%x", sha256.Sum256(checksumInput))
		if got := page[1].Checksum; got != wantChecksum {
			t.Errorf("listed A@3 checksum = %s, want %s", got, wantChecksum)
		}
		if got := page[1].UploadedAtMillis; got != uploaded {
			t.Errorf("listed A@3 upload time = %d, want %d", got, uploaded)
		}
		head := httptest.NewRecorder()
		mux.ServeHTTP(head, httptest.NewRequestWithContext(t.Context(), http.MethodHead, a, nil))
		if want := fmt.Sprintf("%q", wantChecksum); head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("ETag") != want || pinned.Header().Get("ETag") != want {
			t.Errorf("HEAD A = %d %v (%d body bytes), pinned ETag = %s; want both ETags %s", head.Code, head.Header(), head.Body.Len(), pinned.Header().Get("ETag"), want)
		}

		stale := get(t, mux, a+"?seq=1")
		if stale.Code != http.StatusConflict || !strings.Contains(stale.Body.String(), "superseded") {
			t.Errorf("pinned A@1 = %d %s, want 409 superseded", stale.Code, stale.Body)
		}
		if future := get(t, mux, a+"?seq=4"); future.Code != http.StatusNotFound {
			t.Errorf("unpublished A@4 = %d, want 404", future.Code)
		}
		for _, path := range []string{a + "?seq=0", a + "?seq=2&seq=3", "/debug/sessions?after=-1", "/debug/sessions?after=1&after=2"} {
			if got := get(t, mux, path).Code; got != http.StatusBadRequest {
				t.Errorf("GET %s = %d, want 400", path, got)
			}
		}
	})
}

type blockedArchiveResponse struct {
	*httptest.ResponseRecorder
	started chan struct{}
	resume  chan struct{}
}

func (w *blockedArchiveResponse) WriteHeader(status int) {
	close(w.started)
	<-w.resume
	w.ResponseRecorder.WriteHeader(status)
}

func TestServeDebugAlreadyOpenedVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, mux := depositMux(t)
		path := "/debug/" + depositID + ".tar.gz"
		original := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":1}\n"})
		replacement := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":2}\n"})
		postDebug(t, mux, path, original, http.StatusNoContent)
		w := &blockedArchiveResponse{
			ResponseRecorder: httptest.NewRecorder(),
			started:          make(chan struct{}),
			resume:           make(chan struct{}),
		}
		active := make(chan struct{})
		go func() {
			defer close(active)
			mux.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path+"?seq=1", nil))
		}()
		<-w.started
		postDebug(t, mux, path, replacement, http.StatusNoContent)
		close(w.resume)
		<-active
		if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), original) {
			t.Errorf("opened version = %d, matches original: %t", w.Code, bytes.Equal(w.Body.Bytes(), original))
		}
	})
}

func TestServeDebugCanceledAfterBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, mux := depositMux(t)
		path := "/debug/" + depositID + ".tar.gz"
		archive := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":1}\n"})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		body, upload := io.Pipe()
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, body)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer body.Close()
			mux.ServeHTTP(w, req)
		}()
		defer func() {
			upload.Close()
			<-done
		}()

		if _, err := upload.Write(archive); err != nil {
			t.Fatal(err)
		}
		// Cancel the server request after
		// transfer, before releasing EOF.
		cancel()
		upload.Close()
		<-done
		if got, want := w.Result().StatusCode, http.StatusServiceUnavailable; got != want {
			t.Errorf("canceled POST status = %d, want %d", got, want)
		}
		if entries, err := os.ReadDir(h.store.debugDir()); err != nil || len(entries) != 0 {
			t.Errorf("debug directory after canceled POST = %v, %v; want empty", entries, err)
		}
	})
}

func TestInspectDebugArchiveRejectsInvalidCorpus(t *testing.T) {
	valid := depositArchive(t, map[string]string{"session/main.jsonl": "{\"seq\":2}\n"})
	badCRC := bytes.Clone(valid)
	badCRC[len(badCRC)-8] ^= 1
	for _, tt := range []struct {
		name  string
		body  []byte
		files map[string]string
	}{
		{name: "NotGzip", body: []byte("not an archive")},
		{name: "Truncated", body: valid[:len(valid)-4]},
		{name: "BadGzipChecksum", body: badCRC},
		{name: "MissingManifest", files: map[string]string{"session/main.jsonl": "{\"seq\":2}\n"}},
		{name: "MalformedManifest", files: map[string]string{"MANIFEST.json": "{", "session/main.jsonl": "{\"seq\":2}\n"}},
		{name: "ManifestMismatch", files: map[string]string{"MANIFEST.json": `{"format":"yanalyze-manifest","version":1,"files":[]}`, "session/main.jsonl": "{\"seq\":2}\n"}},
		{name: "WrongContentDigest", files: map[string]string{
			"session/main.jsonl": "{\"seq\":2}\n",
			"MANIFEST.json":      `{"format":"yanalyze-manifest","version":1,"files":[{"path":"session/main.jsonl","size":10,"sha256":"40fe96e5dc9e9822902a3f343389fa3cd531c145a19eb55881b0be5e9b0962e7"}]}`,
		}},
		{name: "MalformedMain", body: depositArchive(t, map[string]string{"session/main.jsonl": "{\n"})},
		{name: "MissingMain", body: depositArchive(t, map[string]string{"session/other": "data"})},
		{name: "UnsafePath", files: map[string]string{"../outside": "data"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := tt.body
			if tt.files != nil {
				body = rawDepositArchive(t, tt.files)
			}
			path := filepath.Join(t.TempDir(), "archive.tar.gz")
			if err := os.WriteFile(path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := inspectDebugArchive(path); err == nil {
				t.Error("inspectDebugArchive accepted invalid corpus")
			}
		})
	}
}

func TestServeManifest(t *testing.T) {
	h, mux := depositMux(t)
	if got, want := get(t, mux, "/debug/"+depositID+"/manifest").Code, http.StatusNotFound; got != want {
		t.Errorf("missing deposit status = %d, want %d", got, want)
	}
	if got, want := get(t, mux, "/debug/not-a-uuid/manifest").Code, http.StatusBadRequest; got != want {
		t.Errorf("invalid id status = %d, want %d", got, want)
	}
	const journal = "{\"seq\":1}\n"
	publishDeposit(t, h, map[string]string{"session/main.jsonl": journal})
	recorder := get(t, mux, "/debug/"+depositID+"/manifest")
	if got, want := recorder.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	if got, want := recorder.Header().Get("Content-Type"), "application/json"; got != want {
		t.Errorf("content-type = %q, want %q", got, want)
	}
	var manifest debug.Manifest
	if err := json.Unmarshal(recorder.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if got, want := len(manifest.Files), 1; got != want {
		t.Fatalf("manifest files = %d, want %d", got, want)
	}
	if got, want := manifest.Files[0].Path, "session/main.jsonl"; got != want {
		t.Errorf("manifest path = %q, want %q", got, want)
	}
	if got, want := manifest.Format, "yanalyze-manifest"; got != want {
		t.Errorf("manifest format = %q, want %q", got, want)
	}
	if got, want := manifest.Version, 1; got != want {
		t.Errorf("manifest version = %d, want %d", got, want)
	}
	if got, want := manifest.Files[0].Size, int64(len(journal)); got != want {
		t.Errorf("manifest size = %d, want %d", got, want)
	}
	if got, want := manifest.Files[0].SHA256, fmt.Sprintf("%x", sha256.Sum256([]byte(journal))); got != want {
		t.Errorf("manifest SHA256 = %q, want %q", got, want)
	}
	if got, want := get(t, mux, "/debug/"+depositID+".tar.gz").Code, http.StatusOK; got != want {
		t.Errorf("archive status = %d, want %d", got, want)
	}
}

func TestServeRecordsJournal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := sessionstore.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		journal, err := store.CreateMain(depositID, sessionstore.RuntimeBaseline{
			Inference: sessionstore.InferenceSettings{
				Model: llm.Model{
					URI:             "http://model",
					Backend:         llm.OpenRouter,
					ModelID:         "model",
					MaxOutputTokens: 100,
					ContextWindow:   1000,
				},
				Effort:       llm.EffortNone,
				SystemPrompt: "system",
			},
		})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		message := jsontext.Value(`{"role":"user","text":"hello from the deposited journal"}`)
		if _, err := journal.CommitMessage(sessionstore.MessageInput{Role: llm.RoleUser, Msg: message}); err != nil {
			t.Fatalf("CommitMessage: %v", err)
		}
		contents, err := os.ReadFile(journal.Path())
		if err != nil {
			t.Fatalf("read journal: %v", err)
		}
		h, mux := depositMux(t)
		publishDeposit(t, h, map[string]string{"session/main.jsonl": string(contents)})
		for _, tt := range []struct {
			name  string
			query string
			seqs  []uint64
			next  uint64
			done  bool
		}{
			{
				name: "All",
				seqs: []uint64{1, 2},
				next: 2,
				done: true,
			},
			{
				name:  "First",
				query: "&limit=1",
				seqs:  []uint64{1},
				next:  1,
			},
			{
				name:  "AfterBaseline",
				query: "&after_seq=1&limit=1",
				seqs:  []uint64{2},
				next:  2,
				done:  true,
			},
			{
				name:  "PastEnd",
				query: "&after_seq=2",
				next:  2,
				done:  true,
			},
		} {
			recorder := get(t, mux, "/debug/"+depositID+"/records?path=session/main.jsonl"+tt.query)
			if got, want := recorder.Code, http.StatusOK; got != want {
				t.Fatalf("%s status = %d, want %d", tt.name, got, want)
			}
			var page recordsPage
			if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
				t.Fatalf("decode page: %v", err)
			}
			if got, want := len(page.Records), len(tt.seqs); got != want {
				t.Fatalf("records = %d, want %d", got, want)
			}
			for i, raw := range page.Records {
				var record struct {
					Seq  uint64                  `json:"seq"`
					Type sessionstore.RecordType `json:"type"`
					Msg  jsontext.Value          `json:"msg"`
				}
				if err := json.Unmarshal(raw, &record); err != nil {
					t.Fatalf("decode record: %v", err)
				}
				if got, want := record.Seq, tt.seqs[i]; got != want {
					t.Errorf("seq = %d, want %d", got, want)
				}
				if tt.seqs[i] == 1 {
					if got, want := record.Type, sessionstore.RecordRuntimeBaseline; got != want {
						t.Errorf("type = %q, want %q", got, want)
					}
				} else if got, want := string(record.Msg), string(message); got != want {
					t.Errorf("message = %s, want %s", got, want)
				}
			}
			if got, want := page.NextSeq, tt.next; got != want {
				t.Errorf("next seq = %d, want %d", got, want)
			}
			if got, want := page.Done, tt.done; got != want {
				t.Errorf("done = %t, want %t", got, want)
			}
		}
	})
}

func TestServeRecordsInvalidJournal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, mux := depositMux(t)
		header := `{"build":"test","hostname":"test","session":"` + depositID + `"}` + "\n"
		record := `{"seq":1,"type":"message"}` + "\n"
		files := map[string]string{
			"NullSeq":         record + `{"seq":null}` + "\n",
			"LaterHeader":     record + header,
			"RepeatedHeader":  header + header + record,
			"MalformedRecord": header + "{\n",
			"MissingLaterSeq": header + record + `{"type":"message"}` + "\n",
		}
		deposit := map[string]string{"session/main.jsonl": header + record}
		for name, contents := range files {
			deposit["session/"+name+".jsonl"] = contents
		}
		publishDeposit(t, h, deposit)
		for name := range files {
			for _, afterSeq := range []string{"0", "9"} {
				target := "/debug/" + depositID + "/records?path=session/" + name + ".jsonl&after_seq=" + afterSeq
				if got, want := get(t, mux, target).Code, http.StatusInternalServerError; got != want {
					t.Errorf("%s after seq %s status = %d, want %d", name, afterSeq, got, want)
				}
			}
		}
	})
}

func TestServeRecords(t *testing.T) {
	h, mux := depositMux(t)
	base := "/debug/" + depositID + "/records?path=session/main.jsonl"
	if got, want := get(t, mux, base).Code, http.StatusNotFound; got != want {
		t.Errorf("missing deposit status = %d, want %d", got, want)
	}
	var lines []string
	for seq := 1; seq <= 5; seq++ {
		lines = append(lines, fmt.Sprintf(`{"seq":%d,"type":"message","text":"record %d"}`, seq, seq))
	}
	lines = append(lines, `{"seq":6,"type":"message","text":"`+strings.Repeat("x", 300)+`"}`)
	lines = append(lines, `{"seq":7,"type":"message","text":"last"}`)
	publishDeposit(t, h, map[string]string{
		"session/main.jsonl":   `{"format":2,"session":"` + depositID + `"}` + "\n" + strings.Join(lines, "\n") + "\n",
		"session/broken.jsonl": `{"seq":1}` + "\n" + `{"type":"no seq"}` + "\n",
		"session/notes.txt":    "not records\n",
	})

	for name, target := range map[string]string{
		"MissingPath":    "/debug/" + depositID + "/records",
		"NotJSONL":       "/debug/" + depositID + "/records?path=session/notes.txt",
		"DotDot":         "/debug/" + depositID + "/records?path=session/../main.jsonl",
		"Absolute":       "/debug/" + depositID + "/records?path=/session/main.jsonl",
		"InvalidID":      "/debug/not-a-uuid/records?path=session/main.jsonl",
		"BadAfterSeq":    base + "&after_seq=-1",
		"BadLimit":       base + "&limit=501",
		"BadMaxBytes":    base + "&max_bytes=0",
		"MaxBytesTooBig": base + "&max_bytes=262145",
	} {
		if got, want := get(t, mux, target).Code, http.StatusBadRequest; got != want {
			t.Errorf("%s status = %d, want %d", name, got, want)
		}
	}
	if got, want := get(t, mux, "/debug/"+depositID+"/records?path=session/missing.jsonl").Code, http.StatusNotFound; got != want {
		t.Errorf("missing entry status = %d, want %d", got, want)
	}
	if got, want := get(t, mux, "/debug/"+depositID+"/records?path=session/broken.jsonl").Code, http.StatusInternalServerError; got != want {
		t.Errorf("broken entry status = %d, want %d", got, want)
	}

	page := func(target string) recordsPage {
		t.Helper()
		recorder := get(t, mux, target)
		if got, want := recorder.Code, http.StatusOK; got != want {
			t.Fatalf("%s status = %d, want %d", target, got, want)
		}
		var page recordsPage
		if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil {
			t.Fatalf("decode page: %v", err)
		}
		return page
	}
	seqs := func(page recordsPage) []uint64 {
		t.Helper()
		var got []uint64
		for _, raw := range page.Records {
			var head struct {
				Seq uint64 `json:"seq"`
			}
			if err := json.Unmarshal(raw, &head); err != nil {
				t.Fatalf("decode record %s: %v", raw, err)
			}
			got = append(got, head.Seq)
		}
		return got
	}

	all := page(base)
	if got, want := fmt.Sprint(seqs(all)), "[1 2 3 4 5 6 7]"; got != want {
		t.Errorf("all seqs = %s, want %s", got, want)
	}
	if !all.Done || all.NextSeq != 7 {
		t.Errorf("all page = done %t next %d, want done true next 7", all.Done, all.NextSeq)
	}
	if got, want := string(all.Records[0]), lines[0]; got != want {
		t.Errorf("first record = %s, want %s", got, want)
	}

	first := page(base + "&limit=2")
	if got, want := fmt.Sprint(seqs(first)), "[1 2]"; got != want {
		t.Errorf("limit seqs = %s, want %s", got, want)
	}
	if first.Done || first.NextSeq != 2 {
		t.Errorf("limit page = done %t next %d, want done false next 2", first.Done, first.NextSeq)
	}
	second := page(base + "&limit=2&after_seq=" + fmt.Sprint(first.NextSeq))
	if got, want := fmt.Sprint(seqs(second)), "[3 4]"; got != want {
		t.Errorf("after_seq seqs = %s, want %s", got, want)
	}
	tail := page(base + "&after_seq=5")
	if got, want := fmt.Sprint(seqs(tail)), "[6 7]"; got != want {
		t.Errorf("tail seqs = %s, want %s", got, want)
	}
	if !tail.Done {
		t.Error("tail page not done")
	}
	past := page(base + "&after_seq=7")
	if len(past.Records) != 0 || !past.Done || past.NextSeq != 7 {
		t.Errorf("past page = %+v, want empty done page with next 7", past)
	}

	sized := page(base + "&max_bytes=100")
	if got, want := fmt.Sprint(seqs(sized)), "[1 2]"; got != want {
		t.Errorf("max_bytes seqs = %s, want %s", got, want)
	}
	if sized.Done {
		t.Error("max_bytes page done")
	}
	omitted := page(base + "&after_seq=5&max_bytes=100")
	if got, want := fmt.Sprint(seqs(omitted)), "[6 7]"; got != want {
		t.Errorf("omitted seqs = %s, want %s", got, want)
	}
	if got, want := string(omitted.Records[0]), `{"seq":6,"omitted_bytes":`+fmt.Sprint(len(lines[5]))+`}`; got != want {
		t.Errorf("omitted record = %s, want %s", got, want)
	}
}
