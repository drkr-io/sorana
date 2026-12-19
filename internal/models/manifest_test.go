package models_test

import (
	"os"
	"strings"
	"testing"

	"drkr.io/sorana/internal/models"
)

// The release platforms each need a pinned ONNX Runtime build.
var releasePlatforms = []string{"darwin/arm64", "linux/amd64", "linux/arm64"}

func TestEmbeddedManifestIsPinned(t *testing.T) {
	m := models.Embedded()
	for _, id := range []string{"silero-vad-v6", "smart-turn-v3.2"} {
		e := m.Model(id)
		if e == nil {
			t.Fatalf("manifest lacks %s", id)
		}
		if _, ok := e.Platforms[models.AnyPlatform]; !ok {
			t.Errorf("%s has no %q artefact", id, models.AnyPlatform)
		}
		rt := m.RuntimeEntry(e.Runtime)
		if rt == nil {
			t.Fatalf("%s: runtime %q missing", id, e.Runtime)
		}
		for _, p := range releasePlatforms {
			if _, ok := rt.Platforms[p]; !ok {
				t.Errorf("runtime %s has no build for %s", rt.ID, p)
			}
		}
	}
}

func TestManifestRejectsUnpinnedEntries(t *testing.T) {
	good := `{"models": [{"id": "m", "runtime": "rt",
	  "license": {"spdx": "MIT", "url": "https://example.org/r/` + commit + `/LICENSE", "sha256": "` + sum(nil) + `"},
	  "platforms": {"any": {"url": "https://example.org/r/` + commit + `/m.onnx", "sha256": "` + sum(nil) + `", "size": 1}}}],
	 "runtimes": [{"id": "rt", "version": "1", "api_version": 1,
	  "license": {"spdx": "MIT", "url": "https://example.org/r/` + commit + `/LICENSE", "sha256": "` + sum(nil) + `"},
	  "platforms": {"linux/amd64": {"url": "https://example.org/rt.tgz", "sha256": "` + sum(nil) + `", "size": 1,
	    "archive": "tar.gz", "members": [{"path": "rt/lib/librt.so", "sha256": "` + sum(nil) + `"}]}}}]}`
	if _, err := models.ParseManifest([]byte(good)); err != nil {
		t.Fatalf("good manifest: %v", err)
	}
	for _, tc := range []struct{ name, old, new, want string }{
		{"model URL without commit", "/r/" + commit + "/m.onnx", "/r/main/m.onnx", "not an https URL pinned to a commit"},
		{"licence URL without commit", "/r/" + commit + "/LICENSE", "/r/v1/LICENSE", "m: license.url"},
		{"empty sha256", `m.onnx", "sha256": "` + sum(nil) + `"`, `m.onnx", "sha256": ""`, "not a SHA-256"},
		{"empty SPDX", `"spdx": "MIT"`, `"spdx": ""`, "license.spdx is empty"},
		{"unknown runtime", `"runtime": "rt"`, `"runtime": "cuda"`, `unknown runtime "cuda"`},
		{"escaping member", "rt/lib/librt.so", "../librt.so", "not a clean relative path"},
		{"unknown field", `"size": 1}}}]`, `"size": 1, "mirror": "x"}}}]`, "unknown field"},
	} {
		if !strings.Contains(good, tc.old) {
			t.Fatalf("%s: fixture lacks %q", tc.name, tc.old)
		}
		_, err := models.ParseManifest([]byte(strings.Replace(good, tc.old, tc.new, 1)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}

// TestCheckORTSystemLibrary runs against a real ONNX Runtime library
// named by SORANA_TEST_ORT_LIBRARY, for example one extracted by
// "sorana models fetch".
func TestCheckORTSystemLibrary(t *testing.T) {
	lib := os.Getenv("SORANA_TEST_ORT_LIBRARY")
	if lib == "" {
		t.Skip("SORANA_TEST_ORT_LIBRARY is unset")
	}
	rt := models.Embedded().RuntimeEntry("onnxruntime")
	v, err := models.CheckORT(lib, rt.APIVersion)
	if err != nil {
		t.Fatal(err)
	}
	if v == "" {
		t.Error("empty version string")
	}
	if _, err := models.CheckORT(lib, 1<<20); err == nil {
		t.Error("an API version from the future was accepted")
	}
}

func TestCheckORTRejectsNonLibrary(t *testing.T) {
	p := t.TempDir() + "/libonnxruntime.so"
	if err := os.WriteFile(p, []byte("text"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := models.CheckORT(p, 23); err == nil {
		t.Error("a text file passed the ORT check")
	}
}
