package containerpins

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validManifest() Manifest {
	return Manifest{
		Version: ManifestVersion, Syntax: "docker/dockerfile:1",
		GHVersion:      "v2.106.0",
		GHSHA256AMD64:  "a476449fa9625413c54a3734eded62e9e480e49f421ff08e7f3b3879c059a033",
		GHSHA256ARM64:  "5e8a0c51e1a8345f36bd0b8bb88604b6a5388df16f3ab3e3b9b6d794fa223a67",
		GoVersion:      "1.27.4",
		GoSHA256AMD64:  "7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840",
		GoSHA256ARM64:  "3392582988a273a87ab5043ee1b2c9c17a2c3c00580bf9326c47a2e0aaaeac92",
		GoBuilderImage: "golang:1.27.4-bookworm", RuntimeImage: "node:26.13.1-trixie-slim",
		PiVersion: "1.7.0", TrivyVersion: "0.76.2",
		NPMOverrides: map[string]string{"cross-spawn": "^7.0.7", "minimatch": "^11.0.8"},
	}
}

func TestManifestValidation(t *testing.T) {
	if err := Validate(validManifest()); err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	mutators := map[string]func(*Manifest){
		"bad-version":   func(m *Manifest) { m.Version = 2 },
		"bad-gh":        func(m *Manifest) { m.GHVersion = "2.106.0" },
		"bad-go":        func(m *Manifest) { m.GoVersion = "1.27" },
		"bad-pi":        func(m *Manifest) { m.PiVersion = "latest" },
		"bad-sum-len":   func(m *Manifest) { m.GHSHA256AMD64 = "abc123" },
		"bad-sum-case":  func(m *Manifest) { m.GoSHA256ARM64 = strings.ToUpper(m.GoSHA256ARM64) },
		"bad-syntax":    func(m *Manifest) { m.Syntax = "dockerfile:1" },
		"bad-image":     func(m *Manifest) { m.RuntimeImage = "node" },
		"builder-drift": func(m *Manifest) { m.GoBuilderImage = "golang:1.26.9-bookworm" },
		"bad-override":  func(m *Manifest) { m.NPMOverrides = map[string]string{"bad key!": "^1"} },
	}
	for name, mutate := range mutators {
		m := validManifest()
		mutate(&m)
		if err := Validate(m); err == nil {
			t.Fatalf("%s: invalid manifest accepted", name)
		}
	}
}

func fixtureContainerfile(m Manifest) string {
	return fmt.Sprintf(`# syntax=%s
FROM --platform=$BUILDPLATFORM %s AS go-build
FROM %s AS runtime
ARG GH_VERSION=%s
ARG GH_SHA256_AMD64=%s
ARG GH_SHA256_ARM64=%s
ARG GO_VERSION=%s
ARG GO_SHA256_AMD64=%s
ARG GO_SHA256_ARM64=%s
ARG PI_VERSION=%s
RUN echo hi
`, m.Syntax, m.GoBuilderImage, m.RuntimeImage,
		m.GHVersion, m.GHSHA256AMD64, m.GHSHA256ARM64,
		m.GoVersion, m.GoSHA256AMD64, m.GoSHA256ARM64, m.PiVersion)
}

func TestSyncCheckAndApply(t *testing.T) {
	m := validManifest()
	if problems := SyncCheck(m, fixtureContainerfile(m)); len(problems) != 0 {
		t.Fatalf("consistent fixture reported drift: %v", problems)
	}
	// Drift detection reports every mismatch with expected values.
	drifted := strings.Replace(fixtureContainerfile(m), "ARG GO_VERSION=1.27.4", "ARG GO_VERSION=1.26.0", 1)
	drifted = strings.Replace(drifted, m.GHSHA256AMD64, "0000000000000000000000000000000000000000000000000000000000000000", 1)
	problems := SyncCheck(m, drifted)
	if len(problems) != 2 {
		t.Fatalf("expected 2 drifts, got %v", problems)
	}
	// Apply rewrites atomically and restores sync (idempotent).
	dir := t.TempDir()
	path := filepath.Join(dir, "Containerfile")
	m.GoVersion, m.GoSHA256AMD64 = "1.27.5", strings.Repeat("ab", 32)
	m.GoBuilderImage = "golang:1.27.5-bookworm"
	if err := os.WriteFile(path, []byte(fixtureContainerfile(validManifest())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyManifest(path, m); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if problems := SyncCheck(m, string(data)); len(problems) != 0 {
		t.Fatalf("after apply, drift remains: %v", problems)
	}
	if err := ApplyManifest(path, m); err != nil {
		t.Fatal(err)
	}
	data2, _ := os.ReadFile(path)
	if string(data) != string(data2) {
		t.Fatal("apply must be idempotent")
	}
	// Missing ARG => refuse partial update.
	bad := strings.Replace(fixtureContainerfile(m), "ARG PI_VERSION=1.7.0\n", "", 1)
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyManifest(path, m); err == nil {
		t.Fatal("missing ARG must refuse a partial update")
	}
}

// fakeFetcher serves fixture bodies by URL (fully offline).
type fakeFetcher struct{ routes map[string]string }

func (f fakeFetcher) Get(url string) ([]byte, error) {
	body, ok := f.routes[url]
	if !ok {
		return nil, fmt.Errorf("network error: no route for %s", url)
	}
	return []byte(body), nil
}

var goMetaFixture = `[
  {"version":"go1.28.0","stable":true,"files":[
    {"filename":"go1.28.0.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + strings.Repeat("cd", 32) + `"},
    {"filename":"go1.28.0.linux-arm64.tar.gz","os":"linux","arch":"arm64","kind":"archive","sha256":"` + strings.Repeat("ef", 32) + `"}
  ]},
  {"version":"go1.27.5","stable":true,"files":[
    {"filename":"go1.27.5.linux-amd64.tar.gz","os":"linux","arch":"amd64","kind":"archive","sha256":"` + strings.Repeat("11", 32) + `"},
    {"filename":"go1.27.5.linux-arm64.tar.gz","os":"linux","arch":"arm64","kind":"archive","sha256":"` + strings.Repeat("22", 32) + `"},
    {"filename":"go1.27.5.src.tar.gz","os":"","arch":"","kind":"source","sha256":""}
  ]},
  {"version":"go1.27.4","stable":true,"files":[]}
]`

func TestUpdateGoFromFixtures(t *testing.T) {
	f := fakeFetcher{routes: map[string]string{"https://go.dev/dl/?mode=json": goMetaFixture}}
	next, amd, arm, err := UpdateGo(f, "1.27.4")
	if err != nil {
		t.Fatal(err)
	}
	// go1.28.0 is a minor jump (explicit review); 1.27.5 is compatible.
	if next != "1.27.5" || amd != strings.Repeat("11", 32) || arm != strings.Repeat("22", 32) {
		t.Fatalf("unexpected resolution: %s %s %s", next, amd, arm)
	}
	// Major jump from scratch is refused (explicit review required).
	if _, _, _, err := UpdateGo(f, "1.26.9"); err == nil {
		t.Fatal("minor/major jumps must require explicit review")
	}
	// Missing arch => hard failure.
	f2 := fakeFetcher{routes: map[string]string{"https://go.dev/dl/?mode=json": strings.Replace(goMetaFixture,
		`{"filename":"go1.27.5.linux-arm64.tar.gz","os":"linux","arch":"arm64","kind":"archive","sha256":"`+strings.Repeat("22", 32)+`"},`, "", 1)}}
	if _, _, _, err := UpdateGo(f2, "1.27.4"); err == nil {
		t.Fatal("missing arm64 archive must fail")
	}
	// Malformed checksum => hard failure.
	f3 := fakeFetcher{routes: map[string]string{"https://go.dev/dl/?mode=json": strings.Replace(goMetaFixture,
		strings.Repeat("11", 32), "not-a-hash", 1)}}
	if _, _, _, err := UpdateGo(f3, "1.27.4"); err == nil {
		t.Fatal("malformed sha256 must fail")
	}
	// Network error => hard failure (never a partial update).
	if _, _, _, err := UpdateGo(fakeFetcher{}, "1.27.4"); err == nil {
		t.Fatal("network errors must fail")
	}
}

var ghChecksumsFixture = strings.Repeat("aa", 32) + "  gh_2.107.0_linux_amd64.tar.gz\n" +
	strings.Repeat("bb", 32) + "  gh_2.107.0_linux_arm64.tar.gz\n" +
	strings.Repeat("cc", 32) + "  gh_2.107.0_windows_amd64.zip\n"

func TestUpdateGHFromFixtures(t *testing.T) {
	f := fakeFetcher{routes: map[string]string{
		"https://api.github.com/repos/cli/cli/releases/latest":                           `{"tag_name":"v2.107.0"}`,
		"https://github.com/cli/cli/releases/download/v2.107.0/gh_2.107.0_checksums.txt": ghChecksumsFixture,
	}}
	next, amd, arm, err := UpdateGH(f, "v2.106.0")
	if err != nil {
		t.Fatal(err)
	}
	if next != "v2.107.0" || amd != strings.Repeat("aa", 32) || arm != strings.Repeat("bb", 32) {
		t.Fatalf("unexpected resolution: %s %s %s", next, amd, arm)
	}
	// Ambiguous checksum entry => hard failure.
	ambiguous := ghChecksumsFixture + strings.Repeat("dd", 32) + "  gh_2.107.0_linux_amd64.tar.gz\n"
	f2 := fakeFetcher{routes: map[string]string{
		"https://api.github.com/repos/cli/cli/releases/latest":                           `{"tag_name":"v2.107.0"}`,
		"https://github.com/cli/cli/releases/download/v2.107.0/gh_2.107.0_checksums.txt": ambiguous,
	}}
	if _, _, _, err := UpdateGH(f2, "v2.106.0"); err == nil {
		t.Fatal("ambiguous checksum entries must fail")
	}
	// Missing entry => hard failure.
	f3 := fakeFetcher{routes: map[string]string{
		"https://api.github.com/repos/cli/cli/releases/latest":                           `{"tag_name":"v2.107.0"}`,
		"https://github.com/cli/cli/releases/download/v2.107.0/gh_2.107.0_checksums.txt": strings.Repeat("aa", 32) + "  gh_2.107.0_linux_amd64.tar.gz\n",
	}}
	if _, _, _, err := UpdateGH(f3, "v2.106.0"); err == nil {
		t.Fatal("missing arm64 entry must fail")
	}
	// No compatible upgrade => refuses silently-broken updates.
	f4 := fakeFetcher{routes: map[string]string{
		"https://api.github.com/repos/cli/cli/releases/latest": `{"tag_name":"v3.0.0"}`,
	}}
	if _, _, _, err := UpdateGH(f4, "v2.106.0"); err == nil {
		t.Fatal("major jumps must require explicit review")
	}
}

func TestHTTPFetcherFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusNotFound)
	}))
	defer srv.Close()
	if _, err := (HTTPFetcher{}).Get(srv.URL); err == nil {
		t.Fatal("non-200 must fail closed")
	}
	if _, err := (HTTPFetcher{}).Get("http://127.0.0.1:1/unused"); err == nil {
		t.Fatal("connection errors must fail")
	}
}

func TestManifestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pins.yaml")
	m := validManifest()
	if err := SaveManifest(path, m); err != nil {
		t.Fatal(err)
	}
	got, err := LoadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.GHVersion != m.GHVersion || got.GoSHA256ARM64 != m.GoSHA256ARM64 || got.NPMOverrides["minimatch"] != "^11.0.8" {
		t.Fatalf("round trip mismatch: %+v", got)
	}
}
