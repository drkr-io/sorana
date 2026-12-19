package models

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Errors Ensure wraps. Each fails daemon start.
var (
	// ErrChecksum: a downloaded or cached file does not match its
	// pinned size or SHA-256.
	ErrChecksum = errors.New("checksum mismatch")
	// ErrLicense: a licence text does not match its pinned SHA-256, or
	// the operator has not accepted it.
	ErrLicense = errors.New("licence")
	// ErrOffline: offline mode and a file is not in the cache.
	ErrOffline = errors.New("offline mode")
)

// maxLicenseSize bounds a licence download, whose size is not pinned.
const maxLicenseSize = 1 << 20

// Options configure Ensure.
type Options struct {
	// CacheDir holds fetched files. Required.
	CacheDir string
	// Enabled lists the model IDs to make available.
	Enabled []string
	// Offline forbids network access; every file must be cached.
	Offline bool
	// AcceptedLicenses maps an entry ID to the SHA-256 of the licence
	// text the operator accepted.
	AcceptedLicenses map[string]string
	// ORTLibrary is a system ONNX Runtime library to use instead of
	// fetching one. Its API version is checked.
	ORTLibrary string
	// Platform is "GOOS/GOARCH"; the running platform when empty.
	Platform string
	// Client fetches files; http.DefaultClient when nil.
	Client *http.Client
	// Log receives progress; discarded when nil.
	Log *slog.Logger
}

// Resolved are the verified local files of the enabled models.
type Resolved struct {
	// Models maps each enabled model ID to its file.
	Models map[string]string
	// ONNXRuntime is the ONNX Runtime shared library, or "" when no
	// enabled model needs it.
	ONNXRuntime string
	// ORTAPIVersion is the ORT C API version to request from it.
	ORTAPIVersion uint32
}

// Ensure makes every enabled model, and the runtime it needs, available
// in the cache, fetching what is missing unless offline, and verifies
// each file's SHA-256. It runs at daemon start and from
// "sorana models fetch", never during a call.
func Ensure(ctx context.Context, m *Manifest, o Options) (*Resolved, error) {
	f := &fetcher{o: o, client: o.Client, log: o.Log, platform: o.Platform}
	if f.client == nil {
		f.client = http.DefaultClient
	}
	if f.log == nil {
		f.log = slog.New(slog.DiscardHandler)
	}
	if f.platform == "" {
		f.platform = runtime.GOOS + "/" + runtime.GOARCH
	}
	if o.CacheDir == "" && len(o.Enabled) > 0 {
		return nil, errors.New("models: no cache directory")
	}

	r := &Resolved{Models: make(map[string]string, len(o.Enabled))}
	var rt *Entry
	for _, id := range o.Enabled {
		e := m.Model(id)
		if e == nil {
			return nil, fmt.Errorf("models: unknown model %q; known: %s", id, strings.Join(m.ModelIDs(), ", "))
		}
		p, err := f.ensure(ctx, e)
		if err != nil {
			return nil, err
		}
		r.Models[id] = p
		if rt == nil {
			rt = m.RuntimeEntry(e.Runtime)
		}
	}
	if rt == nil {
		return r, nil
	}
	r.ORTAPIVersion = rt.APIVersion
	if o.ORTLibrary != "" {
		v, err := CheckORT(o.ORTLibrary, rt.APIVersion)
		if err != nil {
			return nil, fmt.Errorf("models: onnxruntime %s: %w", o.ORTLibrary, err)
		}
		f.log.Info("onnxruntime system library", "path", o.ORTLibrary, "version", v, "api_version", rt.APIVersion)
		r.ONNXRuntime = o.ORTLibrary
		return r, nil
	}
	p, err := f.ensure(ctx, rt)
	if err != nil {
		return nil, err
	}
	r.ONNXRuntime = p
	return r, nil
}

type fetcher struct {
	o        Options
	client   *http.Client
	log      *slog.Logger
	platform string
}

// ensure returns the path of e's verified file, fetching it if needed.
func (f *fetcher) ensure(ctx context.Context, e *Entry) (string, error) {
	a, ok := e.Platforms[f.platform]
	if !ok {
		a, ok = e.Platforms[AnyPlatform]
	}
	if !ok {
		return "", fmt.Errorf("models: %s: no build for %s", e.ID, f.platform)
	}
	if err := f.ensureLicense(ctx, e); err != nil {
		return "", fmt.Errorf("models: %s: %w", e.ID, err)
	}
	dir := filepath.Join(f.o.CacheDir, e.ID, a.SHA256)
	files := a.files()
	p, err := f.ensureArtifact(ctx, e, a, dir, files)
	if err != nil {
		return "", fmt.Errorf("models: %s: %w", e.ID, err)
	}
	f.log.Info("model ready", "id", e.ID, "path", p, "license", e.License.SPDX)
	return p, nil
}

func (f *fetcher) ensureLicense(ctx context.Context, e *Entry) error {
	l := e.License
	p := filepath.Join(f.o.CacheDir, "licenses", l.SHA256)
	switch err := verifyFile(p, l.SHA256); {
	case errors.Is(err, os.ErrNotExist):
		if f.o.Offline {
			return fmt.Errorf("%w: licence text %s is not cached in %s; run \"sorana models fetch\" with network access", ErrOffline, l.SPDX, f.o.CacheDir)
		}
		dl, err := f.download(ctx, l.URL, l.SHA256, 0)
		if errors.Is(err, ErrChecksum) {
			return fmt.Errorf("%w: text at %s changed: %w", ErrLicense, l.URL, err)
		}
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.Rename(dl, p); err != nil {
			return err
		}
	case err != nil:
		return fmt.Errorf("%w: cached text %s: %w", ErrLicense, p, err)
	}
	if l.Acceptance && f.o.AcceptedLicenses[e.ID] != l.SHA256 {
		return fmt.Errorf("%w: %s needs acceptance: read %s, then set models.accept_licenses.%s: %s", ErrLicense, l.SPDX, p, e.ID, l.SHA256)
	}
	return nil
}

// ensureArtifact verifies a's files in dir, or fetches them into dir,
// and returns the entry's file.
func (f *fetcher) ensureArtifact(ctx context.Context, e *Entry, a Artifact, dir string, files []file) (string, error) {
	primary := filepath.Join(dir, files[0].name)
	switch _, err := os.Stat(dir); {
	case err == nil:
		return primary, verifyDir(dir, files)
	case !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	if f.o.Offline {
		return "", fmt.Errorf("%w: not cached in %s; run \"sorana models fetch\" with network access", ErrOffline, f.o.CacheDir)
	}

	f.log.Info("fetching model", "id", e.ID, "url", a.URL, "bytes", a.Size)
	dl, err := f.download(ctx, a.URL, a.SHA256, a.Size)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(parent, ".tmp-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if a.Archive == "" {
		err = os.Rename(dl, filepath.Join(tmp, files[0].name))
	} else {
		err = extractTarGz(dl, tmp, a.Members)
		if err == nil {
			err = os.Remove(dl)
		}
	}
	if err != nil {
		return "", err
	}
	// The directory appears complete or not at all. A concurrent fetch
	// may have won the race; then its files are the ones used.
	if err := os.Rename(tmp, dir); err != nil {
		if _, serr := os.Stat(dir); serr != nil {
			return "", err
		}
		return primary, verifyDir(dir, files)
	}
	return primary, nil
}

// verifyDir checks the SHA-256 of each cached file in dir.
func verifyDir(dir string, files []file) error {
	for _, fl := range files {
		p := filepath.Join(dir, fl.name)
		if err := verifyFile(p, fl.sha256); err != nil {
			return fmt.Errorf("cached %s: %w; remove %s to fetch it again", p, err, dir)
		}
	}
	return nil
}

// download fetches url into a partial file named by its SHA-256,
// resuming a previous partial download, and returns the partial's path
// once its size and SHA-256 match. A size of 0 means unknown, bounded by
// maxLicenseSize. A mismatching partial is removed.
func (f *fetcher) download(ctx context.Context, url, sum string, size int64) (string, error) {
	dir := filepath.Join(f.o.CacheDir, ".partial")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, sum)
	limit := size
	if limit == 0 {
		limit = maxLicenseSize
	}
	fl, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return "", err
	}
	defer func() { _ = fl.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, fl)
	if err != nil {
		return "", err
	}
	if n > limit {
		if n, err = restart(fl, h); err != nil {
			return "", err
		}
	}
	got := hex.EncodeToString(h.Sum(nil))
	if n < size || (size == 0 && got != sum) {
		if n, err = f.get(ctx, url, fl, h, n, limit); err != nil {
			return "", err
		}
		got = hex.EncodeToString(h.Sum(nil))
	}
	switch {
	case n > limit:
		err = fmt.Errorf("%w: %s is larger than %d bytes", ErrChecksum, url, limit)
	case size > 0 && n != size:
		err = fmt.Errorf("%w: %s is %d bytes, want %d", ErrChecksum, url, n, size)
	case got != sum:
		err = fmt.Errorf("%w: %s has SHA-256 %s, want %s", ErrChecksum, url, got, sum)
	default:
		return p, fl.Sync()
	}
	_ = fl.Close()
	_ = os.Remove(p)
	return "", err
}

// get appends url's bytes from offset n to fl and h, asking the server
// to resume there, and returns the new length. It reads at most one byte
// past limit, so an oversized body is detected without being stored.
func (f *fetcher) get(ctx context.Context, url string, fl *os.File, h hash.Hash, n, limit int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return n, err
	}
	if n > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(n, 10)+"-")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return n, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusPartialContent && n > 0:
		if !strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes "+strconv.FormatInt(n, 10)+"-") {
			return n, fmt.Errorf("GET %s: resumed at the wrong offset: Content-Range %q", url, resp.Header.Get("Content-Range"))
		}
	case resp.StatusCode == http.StatusOK:
		if n, err = restart(fl, h); err != nil {
			return n, err
		}
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && n > 0:
		// The partial is at least as long as the file: start over.
		if n, err = restart(fl, h); err != nil {
			return n, err
		}
		return f.get(ctx, url, fl, h, 0, limit)
	default:
		return n, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	w, err := io.Copy(io.MultiWriter(fl, h), io.LimitReader(resp.Body, limit-n+1))
	n += w
	if err != nil {
		return n, fmt.Errorf("GET %s: %w; run again to resume", url, err)
	}
	return n, nil
}

// restart empties a partial download.
func restart(fl *os.File, h hash.Hash) (int64, error) {
	h.Reset()
	if err := fl.Truncate(0); err != nil {
		return 0, err
	}
	_, err := fl.Seek(0, io.SeekStart)
	return 0, err
}

// extractTarGz writes each member of the archive at src to dir under its
// base name and verifies its SHA-256.
func extractTarGz(src, dir string, members []Member) error {
	fl, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = fl.Close() }()
	zr, err := gzip.NewReader(fl)
	if err != nil {
		return err
	}
	want := make(map[string]Member, len(members))
	for _, m := range members {
		want[m.Path] = m
	}
	tr := tar.NewReader(zr)
	for len(want) > 0 {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(path.Clean(hdr.Name), "./")
		m, ok := want[name]
		if !ok {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return fmt.Errorf("archive member %s is not a regular file", name)
		}
		if err := writeVerified(filepath.Join(dir, path.Base(name)), tr, m.SHA256); err != nil {
			return fmt.Errorf("archive member %s: %w", name, err)
		}
		delete(want, name)
	}
	for _, m := range members {
		if _, ok := want[m.Path]; ok {
			return fmt.Errorf("archive lacks member %s", m.Path)
		}
	}
	return nil
}

func writeVerified(p string, r io.Reader, sum string) error {
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), r)
	if err == nil {
		err = out.Sync()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("%w: SHA-256 %s, want %s", ErrChecksum, got, sum)
	}
	return nil
}

// verifyFile checks the SHA-256 of the file at p.
func verifyFile(p, sum string) error {
	fl, err := os.Open(p)
	if err != nil {
		return err
	}
	defer func() { _ = fl.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, fl); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("%w: SHA-256 %s, want %s", ErrChecksum, got, sum)
	}
	return nil
}
