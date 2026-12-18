package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hana-ame/azure-go/storage"
	"github.com/gin-gonic/gin"
)

type fakeSDA1Upstream struct {
	puts        int
	lastCT      string
	stored      map[string][]byte
	unknownSize bool
}

func (f *fakeSDA1Upstream) Put(path, ct string, body io.Reader) (*storage.PutResult, error) {
	f.puts++
	f.lastCT = ct
	b, err := io.ReadAll(body)
	if err != nil {
		return nil, err
	}
	remote := fmt.Sprintf("17/obj-%d.png", f.puts)
	f.stored[remote] = b
	return &storage.PutResult{ID: remote, Path: remote, ETag: `"upstream"`}, nil
}

func (f *fakeSDA1Upstream) Get(remote string) (io.ReadCloser, int64, string, error) {
	b, ok := f.stored[remote]
	if !ok {
		return nil, 0, "", errors.New("p.sda1.dev get: 404 Not Found")
	}
	sz := int64(len(b))
	if f.unknownSize {
		sz = -1
	}
	return io.NopCloser(bytes.NewReader(b)), sz, "image/png", nil
}

func (f *fakeSDA1Upstream) Head(remote string) (int64, string, error) {
	b, ok := f.stored[remote]
	if !ok {
		return 0, "", errors.New("p.sda1.dev head: 404 Not Found")
	}
	return int64(len(b)), "image/png", nil
}

func (f *fakeSDA1Upstream) Delete(string) error {
	return errors.New("p.sda1.dev delete not supported")
}

func newTestSDA1Driver(t *testing.T) (*Sda1DBDriver, *fakeSDA1Upstream, *SQLitePathStore, *SQLiteHashStore) {
	t.Helper()
	dir := t.TempDir()
	ps, err := NewSQLitePathStore(filepath.Join(dir, "sda1_paths.db"))
	if err != nil {
		t.Fatal(err)
	}
	hs, err := NewSQLiteHashStore(filepath.Join(dir, "sda1_hashes.db"))
	if err != nil {
		t.Fatal(err)
	}
	up := &fakeSDA1Upstream{stored: map[string][]byte{}}
	return NewSda1DBDriver(up, ps, hs), up, ps, hs
}

func TestSda1DBDriver_RejectsNonImageAndOversize(t *testing.T) {
	drv, up, _, _ := newTestSDA1Driver(t)
	r := setupTestRouter(drv)

	cases := []struct {
		name     string
		body     []byte
		wantCode int
		wantErr  string
	}{
		{"plain text", []byte("not an image at all"), http.StatusUnsupportedMediaType, "InvalidImageFormat"},
		{"empty body", nil, http.StatusUnsupportedMediaType, "InvalidImageFormat"},
		{"avif header", []byte{0x00, 0x00, 0x00, 0x1c, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f', 0, 0, 0, 0}, http.StatusUnsupportedMediaType, "InvalidImageFormat"},
		{"oversize png", append([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A}, make([]byte, sda1MaxImageBytes)...), http.StatusRequestEntityTooLarge, "EntityTooLarge"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/images/bad.bin", bytes.NewReader(tc.body))
			req.Header.Set("Content-Type", "image/png") // spoofed header must not bypass magic-byte check
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d, body=%s", w.Code, tc.wantCode, w.Body.String())
			}
			if !strings.Contains(w.Body.String(), tc.wantErr) {
				t.Fatalf("body = %s, want code %s", w.Body.String(), tc.wantErr)
			}
		})
	}

	if up.puts != 0 {
		t.Fatalf("expected 0 upstream uploads for rejected inputs, got %d", up.puts)
	}
}

func TestSda1DBDriver_AcceptsAllSupportedImageFormats(t *testing.T) {
	cases := []struct {
		name   string
		header []byte
		wantCT string
	}{
		{"png", []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0}, "image/png"},
		{"jpg", []byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0, 0, 0}, "image/jpeg"},
		{"webp", []byte{'R', 'I', 'F', 'F', 0, 0, 0, 0, 'W', 'E', 'B', 'P'}, "image/webp"},
		{"gif", []byte("GIF89a\x01\x00\x01\x00"), "image/gif"},
		{"bmp", []byte{'B', 'M', 0, 0, 0, 0, 0, 0}, "image/bmp"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drv, up, ps, _ := newTestSDA1Driver(t)
			r := setupTestRouter(drv)

			req := httptest.NewRequest(http.MethodPut, "/images/pic."+tc.name, bytes.NewReader(tc.header))
			req.Header.Set("Content-Type", "application/octet-stream")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("PUT %s = %d, body=%s", tc.name, w.Code, w.Body.String())
			}
			if up.lastCT != tc.wantCT {
				t.Fatalf("normalized Content-Type = %q, want %q", up.lastCT, tc.wantCT)
			}
			remote, err := ps.Lookup("images/pic." + tc.name)
			if err != nil || remote == "" {
				t.Fatalf("expected DB mapping, got remote=%q err=%v", remote, err)
			}
		})
	}
}

func TestSda1DBDriver_DedupLifecycleAndOverwrite(t *testing.T) {
	drv, up, ps, _ := newTestSDA1Driver(t)
	up.unknownSize = true // verify GetObject sends exact Content-Length even when upstream returns -1
	r := setupTestRouter(drv)

	png1 := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 1, 2, 3, 4}
	png2 := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 5, 6, 7, 8}

	// First upload
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/images/a.png", bytes.NewReader(png1)))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT a.png = %d, body=%s", w.Code, w.Body.String())
	}
	if up.puts != 1 {
		t.Fatalf("puts = %d, want 1", up.puts)
	}

	// Duplicate upload hits pre-upload MD5 hashStore (0 extra upstream puts)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/images/b.png", bytes.NewReader(png1)))
	if w.Code != http.StatusOK {
		t.Fatalf("PUT b.png = %d, body=%s", w.Code, w.Body.String())
	}
	if up.puts != 1 {
		t.Fatalf("expected dedup to avoid second upstream put, got puts=%d", up.puts)
	}
	if got := w.Header().Get("x-amz-dedup-path"); got != "17/obj-1.png" {
		t.Fatalf("x-amz-dedup-path = %q, want 17/obj-1.png", got)
	}

	// GET returns exact bytes and exact Content-Length despite upstream -1
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/images/b.png", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET b.png = %d, body=%s", w.Code, w.Body.String())
	}
	if !bytes.Equal(w.Body.Bytes(), png1) {
		t.Fatalf("GET b.png bytes mismatch")
	}
	if w.Header().Get("Content-Length") != fmt.Sprintf("%d", len(png1)) {
		t.Fatalf("Content-Length = %q, want %d", w.Header().Get("Content-Length"), len(png1))
	}

	// HEAD succeeds
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "/images/a.png", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("HEAD a.png = %d", w.Code)
	}

	// Logical DELETE removes a.png from paths.db (GET/HEAD -> 404) while b.png stays live
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/images/a.png", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE a.png = %d, want 204", w.Code)
	}
	for _, m := range []string{http.MethodGet, http.MethodHead} {
		w = httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(m, "/images/a.png", nil))
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s a.png after delete = %d, want 404", m, w.Code)
		}
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/images/b.png", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET b.png after deleting a.png = %d, want 200", w.Code)
	}

	// Re-uploading png1 to a new key still reuses hashStore entry (no wasted upload)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/images/c.png", bytes.NewReader(png1)))
	if w.Code != http.StatusOK || up.puts != 1 {
		t.Fatalf("PUT c.png dedup failed: code=%d puts=%d", w.Code, up.puts)
	}

	// Overwrite b.png with png2 updates DB mapping
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/images/b.png", bytes.NewReader(png2)))
	if w.Code != http.StatusOK || up.puts != 2 {
		t.Fatalf("overwrite b.png failed: code=%d puts=%d", w.Code, up.puts)
	}
	if remote, _ := ps.Lookup("images/b.png"); remote != "17/obj-2.png" {
		t.Fatalf("mapping after overwrite = %q, want 17/obj-2.png", remote)
	}
}

func TestS3Controller_DestPSDA1Routing(t *testing.T) {
	gin.SetMode(gin.TestMode)
	defaultDrv := &mockDriver{putResult: &storage.PutResult{ID: "azure-1", ETag: `"az"`}}
	sda1Drv, up, ps, _ := newTestSDA1Driver(t)

	s3 := NewS3Controller(defaultDrv)
	s3.SetSda1Driver(sda1Drv)

	r := gin.New()
	r.PUT("/:bucket/*key", s3.PutObject)
	r.GET("/:bucket/*key", s3.GetObject)

	// Without ?dest=p.sda1.dev -> default azure driver
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/mybucket/note.txt", bytes.NewBufferString("text")))
	if w.Code != http.StatusOK || w.Header().Get("ETag") != `"az"` || up.puts != 0 {
		t.Fatalf("default route failed: code=%d etag=%s puts=%d", w.Code, w.Header().Get("ETag"), up.puts)
	}

	// With ?dest=p.sda1.dev -> rejects non-image with 415
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/images/note.txt?dest=p.sda1.dev", bytes.NewBufferString("text")))
	if w.Code != http.StatusUnsupportedMediaType || up.puts != 0 {
		t.Fatalf("sda1 route text = %d puts=%d, want 415 / 0", w.Code, up.puts)
	}

	// With ?dest=p.sda1.dev -> accepts PNG and writes DB
	png := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 9, 9, 9, 9}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/images/ok.png?dest=p.sda1.dev", bytes.NewReader(png)))
	if w.Code != http.StatusOK || up.puts != 1 {
		t.Fatalf("sda1 route png = %d puts=%d, body=%s", w.Code, up.puts, w.Body.String())
	}
	if remote, _ := ps.Lookup("images/ok.png"); remote != "17/obj-1.png" {
		t.Fatalf("db mapping = %q, want 17/obj-1.png", remote)
	}
}

func TestListenBucket_AllowsAnonymousWhenTokenEmpty(t *testing.T) {
	drv, up, _, _ := newTestSDA1Driver(t)
	errCh := make(chan error, 1)
	go func() {
		errCh <- ListenBucket("127.0.0.1:18082", "images", drv, "")
	}()

	var resp *http.Response
	var err error
	for i := 0; i < 50; i++ {
		resp, err = http.Get("http://127.0.0.1:18082/missing.png")
		if err == nil {
			break
		}
		select {
		case listenErr := <-errCh:
			t.Fatalf("ListenBucket failed: %v", listenErr)
		default:
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("server did not start: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("anonymous GET missing key = %d, want 404 (not 401)", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodPut, "http://127.0.0.1:18082/bad.png", bytes.NewBufferString("text"))
	putResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	putResp.Body.Close()
	if putResp.StatusCode != http.StatusUnsupportedMediaType || up.puts != 0 {
		t.Fatalf("anonymous PUT non-image = %d puts=%d, want 415 / 0", putResp.StatusCode, up.puts)
	}
}
