package models_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"drkr.io/sorana/internal/models"
)

const commit = "0123456789abcdef0123456789abcdef01234567"

var (
	modelBytes   = bytes.Repeat([]byte("fake onnx weights "), 4096)
	licenseText  = []byte("Fake Licence\n\nUse it.\n")
	libBytes     = bytes.Repeat([]byte("\x7fELF fake runtime "), 2048)
	noticesBytes = []byte("third party notices\n")
)

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func tarGz(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, name := range []string{"ort/lib/libonnxruntime.so.1", "ort/lib/libonnxruntime.so.1.0.0", "ort/ThirdPartyNotices.txt"} {
		if name == "ort/lib/libonnxruntime.so.1" {
			if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: "libonnxruntime.so.1.0.0"}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		b := files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(b))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// server serves fake artefacts over TLS and records each request.
type server struct {
	*httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	// cut serves only the first n bytes of a path once, then drops the
	// connection.
	cut map[string]int
	// noRange answers range requests with the whole file.
	noRange bool
	reqs    []string // "path range"
}

func newServer(t *testing.T) *server {
	s := &server{files: map[string][]byte{}, cut: map[string]int{}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.reqs = append(s.reqs, r.URL.Path+" "+r.Header.Get("Range"))
		b, ok := s.files[r.URL.Path]
		n, cut := s.cut[r.URL.Path]
		delete(s.cut, r.URL.Path)
		noRange := s.noRange
		s.mu.Unlock()
		switch {
		case !ok:
			http.NotFound(w, r)
		case cut:
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			_, _ = w.Write(b[:n])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		default:
			if noRange {
				r.Header.Del("Range")
			}
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(b))
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// set changes the server under its lock; handlers run concurrently.
func (s *server) set(fn func(s *server)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

func (s *server) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reqs...)
}

// fixture is a manifest of one model on one runtime, served by srv.
type fixture struct {
	srv      *server
	manifest *models.Manifest
	opts     models.Options
}

const (
	modelPath   = "/m/resolve/" + commit + "/model.onnx"
	licensePath = "/m/raw/" + commit + "/LICENSE"
	ortPath     = "/ort/releases/ort-1.0.0.tgz"
	ortLicPath  = "/ort/raw/" + commit + "/LICENSE"
)

func newFixture(t *testing.T) *fixture {
	t.Helper()
	srv := newServer(t)
	archive := tarGz(t, map[string][]byte{
		"ort/lib/libonnxruntime.so.1.0.0": libBytes,
		"ort/ThirdPartyNotices.txt":       noticesBytes,
	})
	srv.set(func(s *server) {
		s.files[modelPath] = modelBytes
		s.files[licensePath] = licenseText
		s.files[ortPath] = archive
		s.files[ortLicPath] = licenseText
	})
	lic := func(p string) models.License {
		return models.License{SPDX: "LicenseRef-Fake", URL: srv.URL + p, SHA256: sum(licenseText)}
	}
	m := &models.Manifest{
		Models: []models.Entry{{
			ID:      "vad",
			Runtime: "onnxruntime",
			License: lic(licensePath),
			Platforms: map[string]models.Artifact{models.AnyPlatform: {
				URL: srv.URL + modelPath, SHA256: sum(modelBytes), Size: int64(len(modelBytes)),
			}},
		}},
		Runtimes: []models.Entry{{
			ID:         "onnxruntime",
			Version:    "1.0.0",
			APIVersion: 23,
			License:    lic(ortLicPath),
			Platforms: map[string]models.Artifact{"linux/amd64": {
				URL: srv.URL + ortPath, SHA256: sum(archive), Size: int64(len(archive)),
				Archive: models.ArchiveTarGz,
				Members: []models.Member{
					{Path: "ort/lib/libonnxruntime.so.1.0.0", SHA256: sum(libBytes)},
					{Path: "ort/ThirdPartyNotices.txt", SHA256: sum(noticesBytes)},
				},
			}},
		}},
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	return &fixture{srv: srv, manifest: m, opts: models.Options{
		CacheDir: t.TempDir(),
		Enabled:  []string{"vad"},
		Platform: "linux/amd64",
		Client:   srv.Client(),
	}}
}

func (f *fixture) ensure(t *testing.T) (*models.Resolved, error) {
	t.Helper()
	return models.Ensure(t.Context(), f.manifest, f.opts)
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestEnsureFetchesVerifiesAndReusesCache(t *testing.T) {
	f := newFixture(t)
	r, err := f.ensure(t)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, r.Models["vad"]), modelBytes) {
		t.Error("model file differs from the served one")
	}
	if !bytes.Equal(mustRead(t, r.ONNXRuntime), libBytes) || filepath.Base(r.ONNXRuntime) != "libonnxruntime.so.1.0.0" {
		t.Errorf("runtime %s is not the extracted library", r.ONNXRuntime)
	}
	if !bytes.Equal(mustRead(t, filepath.Join(filepath.Dir(r.ONNXRuntime), "ThirdPartyNotices.txt")), noticesBytes) {
		t.Error("notices not extracted beside the runtime")
	}
	if r.ORTAPIVersion != 23 {
		t.Errorf("ORTAPIVersion = %d, want 23", r.ORTAPIVersion)
	}
	n := len(f.srv.requests())

	// A later offline start uses the cache and makes no request.
	f.opts.Offline = true
	r2, err := f.ensure(t)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Models["vad"] != r.Models["vad"] || r2.ONNXRuntime != r.ONNXRuntime {
		t.Errorf("offline resolved %+v, want %+v", r2, r)
	}
	if got := len(f.srv.requests()); got != n {
		t.Errorf("offline start made %d requests", got-n)
	}
}

func TestChecksumMismatchFailsStart(t *testing.T) {
	f := newFixture(t)
	f.srv.set(func(s *server) { s.files[modelPath] = append([]byte("tampered "), modelBytes[9:]...) })
	_, err := f.ensure(t)
	if !errors.Is(err, models.ErrChecksum) {
		t.Fatalf("err = %v, want ErrChecksum", err)
	}
	if !strings.Contains(err.Error(), "vad") {
		t.Errorf("error %q does not name the model", err)
	}
	assertNoArtifact(t, f, "vad")

	// The bad partial is gone: a fixed upstream is fetched from scratch.
	f.srv.set(func(s *server) { s.files[modelPath] = modelBytes })
	if _, err := f.ensure(t); err != nil {
		t.Fatal(err)
	}
	var last string
	for _, r := range f.srv.requests() {
		if strings.HasPrefix(r, modelPath) {
			last = r
		}
	}
	if last != modelPath+" " {
		t.Errorf("refetch requested %q, want a full GET of the model", last)
	}
}

func TestOversizedDownloadFails(t *testing.T) {
	f := newFixture(t)
	f.srv.set(func(s *server) { s.files[modelPath] = append(append([]byte(nil), modelBytes...), "extra"...) })
	if _, err := f.ensure(t); !errors.Is(err, models.ErrChecksum) {
		t.Fatalf("err = %v, want ErrChecksum", err)
	}
}

func TestArchiveMemberMismatchFailsStart(t *testing.T) {
	f := newFixture(t)
	rt := &f.manifest.Runtimes[0]
	a := rt.Platforms["linux/amd64"]
	a.Members = append([]models.Member(nil), a.Members...)
	a.Members[0].SHA256 = sum([]byte("another library"))
	rt.Platforms["linux/amd64"] = a
	_, err := f.ensure(t)
	if !errors.Is(err, models.ErrChecksum) || !strings.Contains(err.Error(), "libonnxruntime.so.1.0.0") {
		t.Fatalf("err = %v, want ErrChecksum naming the member", err)
	}
	assertNoArtifact(t, f, "onnxruntime")
}

func TestCorruptCacheFailsStart(t *testing.T) {
	f := newFixture(t)
	r, err := f.ensure(t)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.Models["vad"], []byte("bit rot"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.opts.Offline = true
	if _, err := f.ensure(t); !errors.Is(err, models.ErrChecksum) {
		t.Fatalf("err = %v, want ErrChecksum", err)
	}
}

func TestLicenseTextMismatchFailsStart(t *testing.T) {
	f := newFixture(t)
	f.srv.set(func(s *server) { s.files[licensePath] = []byte("Fake Licence v2\n\nNow with conditions.\n") })
	_, err := f.ensure(t)
	if !errors.Is(err, models.ErrLicense) {
		t.Fatalf("err = %v, want ErrLicense", err)
	}
	for _, r := range f.srv.requests() {
		if strings.HasPrefix(r, modelPath) {
			t.Errorf("model fetched despite a changed licence: %q", r)
		}
	}
}

func TestLicenseAcceptanceBoundToHash(t *testing.T) {
	f := newFixture(t)
	f.manifest.Models[0].License.Acceptance = true
	want := sum(licenseText)

	_, err := f.ensure(t)
	if !errors.Is(err, models.ErrLicense) || !strings.Contains(err.Error(), "models.accept_licenses.vad: "+want) {
		t.Fatalf("not accepted: err = %v, want ErrLicense telling the hash to accept", err)
	}

	f.opts.AcceptedLicenses = map[string]string{"vad": sum([]byte("an older licence text"))}
	if _, err := f.ensure(t); !errors.Is(err, models.ErrLicense) {
		t.Fatalf("accepted another text: err = %v, want ErrLicense", err)
	}
	for _, r := range f.srv.requests() {
		if strings.HasPrefix(r, modelPath) {
			t.Fatalf("model fetched before acceptance: %q", r)
		}
	}

	f.opts.AcceptedLicenses = map[string]string{"vad": want}
	if _, err := f.ensure(t); err != nil {
		t.Fatalf("accepted: %v", err)
	}
}

func TestOfflineColdCacheFailsClearly(t *testing.T) {
	f := newFixture(t)
	f.opts.Offline = true
	_, err := f.ensure(t)
	if !errors.Is(err, models.ErrOffline) {
		t.Fatalf("err = %v, want ErrOffline", err)
	}
	for _, want := range []string{"vad", f.opts.CacheDir, "sorana models fetch"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if reqs := f.srv.requests(); len(reqs) != 0 {
		t.Errorf("offline made requests %q", reqs)
	}
}

func TestInterruptedDownloadResumesAtomically(t *testing.T) {
	f := newFixture(t)
	half := len(modelBytes) / 2
	f.srv.set(func(s *server) { s.cut[modelPath] = half })
	if _, err := f.ensure(t); err == nil {
		t.Fatal("interrupted download succeeded")
	}
	assertNoArtifact(t, f, "vad")

	r, err := f.ensure(t)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, r.Models["vad"]), modelBytes) {
		t.Error("resumed file differs from the served one")
	}
	var ranges []string
	for _, req := range f.srv.requests() {
		if strings.HasPrefix(req, modelPath) {
			ranges = append(ranges, strings.TrimPrefix(req, modelPath+" "))
		}
	}
	if want := []string{"", "bytes=" + strconv.Itoa(half) + "-"}; strings.Join(ranges, "|") != strings.Join(want, "|") {
		t.Errorf("model requests had ranges %q, want %q", ranges, want)
	}
}

func TestResumeIgnoredByServerRestarts(t *testing.T) {
	f := newFixture(t)
	f.srv.set(func(s *server) { s.cut[modelPath] = len(modelBytes) / 3 })
	if _, err := f.ensure(t); err == nil {
		t.Fatal("interrupted download succeeded")
	}
	f.srv.set(func(s *server) { s.noRange = true })
	r, err := f.ensure(t)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mustRead(t, r.Models["vad"]), modelBytes) {
		t.Error("file differs after a server ignored the range")
	}
}

func TestSystemRuntimeIsCheckedNotFetched(t *testing.T) {
	f := newFixture(t)
	lib := filepath.Join(t.TempDir(), "libonnxruntime.so")
	if err := os.WriteFile(lib, []byte("not a shared library"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.opts.ORTLibrary = lib
	_, err := f.ensure(t)
	if err == nil || !strings.Contains(err.Error(), lib) {
		t.Fatalf("err = %v, want the bad system library reported", err)
	}
	for _, r := range f.srv.requests() {
		if strings.HasPrefix(r, ortPath) {
			t.Errorf("runtime fetched despite a system library: %q", r)
		}
	}
}

func TestNoModelsEnabledFetchesNothing(t *testing.T) {
	f := newFixture(t)
	f.opts.Enabled = nil
	r, err := f.ensure(t)
	if err != nil {
		t.Fatal(err)
	}
	if r.ONNXRuntime != "" || len(r.Models) != 0 || len(f.srv.requests()) != 0 {
		t.Errorf("resolved %+v with %d requests, want nothing", r, len(f.srv.requests()))
	}
}

func TestUnsupportedPlatformFails(t *testing.T) {
	f := newFixture(t)
	f.opts.Platform = "plan9/amd64"
	if _, err := f.ensure(t); err == nil || !strings.Contains(err.Error(), "no build for plan9/amd64") {
		t.Fatalf("err = %v, want no build for the platform", err)
	}
}

// assertNoArtifact checks that a failed fetch left no cached files for
// id, only possibly a partial download.
func assertNoArtifact(t *testing.T, f *fixture, id string) {
	t.Helper()
	des, err := os.ReadDir(filepath.Join(f.opts.CacheDir, id))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range des {
		t.Errorf("failed fetch left %s/%s", id, de.Name())
	}
}
