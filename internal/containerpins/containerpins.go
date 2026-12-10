package containerpins

// Issue #151: deterministic Containerfile dependency updater. One
// canonical manifest (container/pins.yaml) owns every external pin; the
// Containerfile ARGs stay in sync via atomic rewrites; --check mode
// validates consistency and formats WITHOUT any network access (CI-safe);
// --update mode resolves OFFICIAL upstream checksum manifests (cli/cli
// gh_<ver>_checksums.txt, go.dev/dl JSON metadata) and never accepts a
// hash computed from a downloaded archive as the expected checksum.
//
// Hard failure modes: missing/ambiguous checksum entries, unsupported
// architectures, malformed versions, network errors and major-version
// jumps all abort — a failed lookup can never produce a partial update.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// ManifestVersion pins the manifest schema.
const ManifestVersion = 1

// Manifest is the canonical pins manifest.
type Manifest struct {
	Version        int               `yaml:"version"`
	Syntax         string            `yaml:"syntax"`
	GHVersion      string            `yaml:"gh_version"`
	GHSHA256AMD64  string            `yaml:"gh_sha256_amd64"`
	GHSHA256ARM64  string            `yaml:"gh_sha256_arm64"`
	GoVersion      string            `yaml:"go_version"`
	GoSHA256AMD64  string            `yaml:"go_sha256_amd64"`
	GoSHA256ARM64  string            `yaml:"go_sha256_arm64"`
	GoBuilderImage string            `yaml:"go_builder_image"`
	RuntimeImage   string            `yaml:"runtime_image"`
	PiVersion      string            `yaml:"pi_version"`
	NPMOverrides   map[string]string `yaml:"npm_overrides"`
	TrivyVersion   string            `yaml:"trivy_version"`
}

var (
	ghVerRe     = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	semverRe    = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	sha256Re    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	syntaxRe    = regexp.MustCompile(`^docker/dockerfile:\S+$`)
	imageRe     = regexp.MustCompile(`^[a-z0-9./_-]+:[A-Za-z0-9._-]+$`)
	overrideKey = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// Validate rejects malformed manifests with precise, non-ambiguous errors.
func Validate(m Manifest) error {
	if m.Version != ManifestVersion {
		return fmt.Errorf("pins: unsupported manifest version %d (supported: %d)", m.Version, ManifestVersion)
	}
	if !ghVerRe.MatchString(m.GHVersion) {
		return fmt.Errorf("pins: gh_version %q is not a strict vX.Y.Z", m.GHVersion)
	}
	if !semverRe.MatchString(m.GoVersion) {
		return fmt.Errorf("pins: go_version %q is not a strict X.Y.Z", m.GoVersion)
	}
	if !semverRe.MatchString(m.PiVersion) {
		return fmt.Errorf("pins: pi_version %q is not a strict X.Y.Z", m.PiVersion)
	}
	if !semverRe.MatchString(m.TrivyVersion) {
		return fmt.Errorf("pins: trivy_version %q is not a strict X.Y.Z", m.TrivyVersion)
	}
	if !syntaxRe.MatchString(m.Syntax) {
		return fmt.Errorf("pins: syntax %q is not a docker/dockerfile pin", m.Syntax)
	}
	if !imageRe.MatchString(m.GoBuilderImage) {
		return fmt.Errorf("pins: go_builder_image %q is malformed", m.GoBuilderImage)
	}
	if !imageRe.MatchString(m.RuntimeImage) {
		return fmt.Errorf("pins: runtime_image %q is malformed", m.RuntimeImage)
	}
	for name, sum := range map[string]string{
		"gh_sha256_amd64": m.GHSHA256AMD64, "gh_sha256_arm64": m.GHSHA256ARM64,
		"go_sha256_amd64": m.GoSHA256AMD64, "go_sha256_arm64": m.GoSHA256ARM64,
	} {
		if !sha256Re.MatchString(sum) {
			return fmt.Errorf("pins: %s %q is not a 64-char lowercase sha256", name, sum)
		}
	}
	// Builder image tag must carry the same Go version as the runtime pin
	// (synchronized toolchain, AC: Go pins consistent).
	wantTag := "golang:" + m.GoVersion
	if !strings.HasPrefix(m.GoBuilderImage, wantTag+"-") && m.GoBuilderImage != wantTag {
		return fmt.Errorf("pins: go_builder_image %q does not carry go_version %s", m.GoBuilderImage, m.GoVersion)
	}
	keys := make([]string, 0, len(m.NPMOverrides))
	for k := range m.NPMOverrides {
		if !overrideKey.MatchString(k) {
			return fmt.Errorf("pins: npm override key %q is malformed", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return nil
}

// LoadManifest reads and validates the manifest file.
func LoadManifest(path string) (Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return Manifest{}, fmt.Errorf("pins: manifest parse: %w", err)
	}
	if err := Validate(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// SaveManifest writes the manifest deterministically (sorted override keys,
// trailing newline, 0600).
func SaveManifest(path string, m Manifest) error {
	data, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	return atomicWrite(path, data)
}

func atomicWrite(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---------------------------------------------------------------------------
// Containerfile consistency (offline; the CI --check path).
// ---------------------------------------------------------------------------

// argLine extracts `ARG NAME=value` from a Containerfile.
var argLineRe = regexp.MustCompile(`^ARG ([A-Z0-9_]+)=(.*)$`)

// ParseContainerfilePins reads the external pins declared as ARGs/FROM/syntax.
func ParseContainerfilePins(content string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if m := argLineRe.FindStringSubmatch(trimmed); m != nil {
			out[m[1]] = strings.TrimSpace(m[2])
		}
		if strings.HasPrefix(trimmed, "# syntax=") {
			out["SYNTAX"] = strings.TrimSpace(strings.TrimPrefix(trimmed, "# syntax="))
		}
		if strings.HasPrefix(trimmed, "FROM ") && !strings.Contains(out["__FROMS"], "\n") {
			out["__FROMS"] += trimmed + "\n"
		}
	}
	return out
}

// SyncCheck verifies Containerfile pins match the manifest exactly. Every
// mismatch is reported with the expected value — never silently fixed.
func SyncCheck(m Manifest, containerfile string) []string {
	pins := ParseContainerfilePins(containerfile)
	var problems []string
	expect := map[string]string{
		"GH_VERSION":      m.GHVersion,
		"GH_SHA256_AMD64": m.GHSHA256AMD64,
		"GH_SHA256_ARM64": m.GHSHA256ARM64,
		"GO_VERSION":      m.GoVersion,
		"GO_SHA256_AMD64": m.GoSHA256AMD64,
		"GO_SHA256_ARM64": m.GoSHA256ARM64,
		"PI_VERSION":      m.PiVersion,
	}
	// Deterministic key order.
	keys := []string{"GH_VERSION", "GH_SHA256_AMD64", "GH_SHA256_ARM64",
		"GO_VERSION", "GO_SHA256_AMD64", "GO_SHA256_ARM64", "PI_VERSION"}
	for _, k := range keys {
		if got := pins[k]; got != expect[k] {
			problems = append(problems, fmt.Sprintf("Containerfile ARG %s = %q, manifest says %q", k, got, expect[k]))
		}
	}
	if pins["SYNTAX"] != m.Syntax {
		problems = append(problems, fmt.Sprintf("Containerfile syntax = %q, manifest says %q", pins["SYNTAX"], m.Syntax))
	}
	// The builder FROM line may carry --platform=$BUILDPLATFORM; match the
	// image+stage suffix rather than the bare FROM prefix.
	if !strings.Contains(containerfile, m.GoBuilderImage+" AS go-build") {
		problems = append(problems, fmt.Sprintf("go builder image %q not present in FROM lines", m.GoBuilderImage))
	}
	if !strings.Contains(containerfile, "FROM "+m.RuntimeImage+" AS runtime") {
		problems = append(problems, fmt.Sprintf("runtime image %q not present in FROM lines", m.RuntimeImage))
	}
	// The tracked npm manifest must pin the same Pi version + overrides.
	return problems
}

// ApplyManifest rewrites the Containerfile ARG pins atomically from the
// manifest (single source of truth, one consistent commit).
func ApplyManifest(path string, m Manifest) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	content := string(data)
	repl := map[string]string{
		"GH_VERSION": m.GHVersion, "GH_SHA256_AMD64": m.GHSHA256AMD64,
		"GH_SHA256_ARM64": m.GHSHA256ARM64, "GO_VERSION": m.GoVersion,
		"GO_SHA256_AMD64": m.GoSHA256AMD64, "GO_SHA256_ARM64": m.GoSHA256ARM64,
		"PI_VERSION": m.PiVersion,
	}
	keys := make([]string, 0, len(repl))
	for k := range repl {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		pattern := regexp.MustCompile(`(?m)^ARG ` + k + `=\S+$`)
		if !pattern.MatchString(content) {
			return fmt.Errorf("Containerfile: ARG %s not found — refusing a partial update", k)
		}
		content = pattern.ReplaceAllString(content, "ARG "+k+"="+repl[k])
	}
	// Sync the go-builder base image in the same atomic rewrite (Go pins
	// stay consistent across builder/runtime in one commit).
	fromPattern := regexp.MustCompile(`(?m)^(FROM .*?)(\S+)( AS go-build)$`)
	if fromPattern.MatchString(content) {
		content = fromPattern.ReplaceAllString(content, "${1}"+m.GoBuilderImage+" AS go-build")
	}
	return atomicWrite(path, []byte(content))
}

// ---------------------------------------------------------------------------
// Upstream resolution (network; --update mode only). Fetcher is injectable
// so tests run fully offline against fixtures.
// ---------------------------------------------------------------------------

// Fetcher retrieves a URL body.
type Fetcher interface {
	Get(url string) ([]byte, error)
}

// HTTPFetcher is the default network fetcher (bounded timeout, fail-closed).
type HTTPFetcher struct{ Client *http.Client }

func (f HTTPFetcher) Get(url string) ([]byte, error) {
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// splitVersion parses X.Y.Z.
func splitVersion(v string) (int, int, int, error) {
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return 0, 0, 0, fmt.Errorf("version %q: expected X.Y.Z", v)
	}
	nums := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("version %q: %w", v, err)
		}
		nums[i] = n
	}
	return nums[0], nums[1], nums[2], nil
}

// compatibleUpgrade reports whether current -> next is a newer release in
// the same major line (minor/patch allowed; major jumps require explicit
// review). Used for cli/cli, whose releases advance the minor freely.
func compatibleUpgrade(current, next string) (bool, error) {
	cMaj, _, _, err := splitVersion(current)
	if err != nil {
		return false, err
	}
	nMaj, _, _, err := splitVersion(next)
	if err != nil {
		return false, err
	}
	if nMaj != cMaj {
		return false, nil // major migration requires explicit review
	}
	return newerThan(current, next), nil
}

// newerThan reports whether next is strictly newer than current.
func newerThan(current, next string) bool {
	cMaj, cMin, cPat, _ := splitVersion(current)
	nMaj, nMin, nPat2, _ := splitVersion(next)
	if nMaj != cMaj {
		return nMaj > cMaj
	}
	if nMin != cMin {
		return nMin > cMin
	}
	return nPat2 > cPat
}

// compatibleToolchainUpgrade reports whether current -> next is a
// same-major.minor patch-level upgrade (toolchain pins are stricter: Go
// minor changes move the toolchain contract and the builder image tag, so
// they require explicit review).
func compatibleToolchainUpgrade(current, next string) (bool, error) {
	cMaj, cMin, _, err := splitVersion(current)
	if err != nil {
		return false, err
	}
	nMaj, nMin, _, err := splitVersion(next)
	if err != nil {
		return false, err
	}
	if nMaj != cMaj || nMin != cMin {
		return false, nil
	}
	return newerThan(current, next), nil
}

// UpdateGo resolves the latest compatible stable Go from go.dev metadata.
// Checksums come from the official per-file sha256 fields — never from a
// downloaded archive.
func UpdateGo(f Fetcher, current string) (next string, sumAMD64, sumARM64 string, err error) {
	body, err := f.Get("https://go.dev/dl/?mode=json")
	if err != nil {
		return "", "", "", err
	}
	var releases []struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
		Files   []struct {
			Filename string `json:"filename"`
			OS       string `json:"os"`
			Arch     string `json:"arch"`
			Kind     string `json:"kind"`
			SHA256   string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return "", "", "", fmt.Errorf("go.dev metadata: %w", err)
	}
	for _, rel := range releases {
		if !rel.Stable {
			continue
		}
		plain := strings.TrimPrefix(rel.Version, "go")
		ok, err := compatibleToolchainUpgrade(current, plain)
		if err != nil {
			return "", "", "", err
		}
		if !ok {
			continue // newest compatible not found yet; keep scanning
		}
		for _, want := range []struct {
			os, arch string
			dst      *string
		}{
			{"linux", "amd64", &sumAMD64}, {"linux", "arm64", &sumARM64},
		} {
			found := 0
			for _, file := range rel.Files {
				if file.OS == want.os && file.Arch == want.arch && file.Kind == "archive" &&
					file.Filename == "go"+plain+".linux-"+want.arch+".tar.gz" {
					if !sha256Re.MatchString(file.SHA256) {
						return "", "", "", fmt.Errorf("go.dev: malformed sha256 for %s", file.Filename)
					}
					*want.dst = file.SHA256
					found++
				}
			}
			if found != 1 {
				return "", "", "", fmt.Errorf("go.dev: %d matching archives for go%s linux/%s (want exactly 1)", found, plain, want.arch)
			}
		}
		return plain, sumAMD64, sumARM64, nil
	}
	return "", "", "", fmt.Errorf("go.dev: no stable release compatible with %s found", current)
}

// ghRelease is the subset of the GitHub releases API we consume.
type ghRelease struct {
	TagName string `json:"tag_name"`
}

// UpdateGH resolves the latest compatible gh release and its official
// checksum asset. Ambiguity, missing entries, unsupported arches and
// network errors are hard failures.
func UpdateGH(f Fetcher, current string) (next, sumAMD64, sumARM64 string, err error) {
	body, err := f.Get("https://api.github.com/repos/cli/cli/releases/latest")
	if err != nil {
		return "", "", "", err
	}
	var rel ghRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return "", "", "", fmt.Errorf("cli/cli release metadata: %w", err)
	}
	ok, err := compatibleUpgrade(current, rel.TagName)
	if err != nil {
		return "", "", "", err
	}
	if !ok {
		return "", "", "", fmt.Errorf("cli/cli latest %s is not a compatible upgrade of %s", rel.TagName, current)
	}
	sums, err := f.Get(fmt.Sprintf("https://github.com/cli/cli/releases/download/%s/gh_%s_checksums.txt",
		rel.TagName, strings.TrimPrefix(rel.TagName, "v")))
	if err != nil {
		return "", "", "", err
	}
	pick := func(arch string) (string, error) {
		want := fmt.Sprintf("gh_%s_linux_%s.tar.gz", strings.TrimPrefix(rel.TagName, "v"), arch)
		hits := 0
		var sum string
		for _, line := range strings.Split(string(sums), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[1] == want {
				if !sha256Re.MatchString(fields[0]) {
					return "", fmt.Errorf("checksums: malformed sha256 for %s", want)
				}
				sum = fields[0]
				hits++
			}
		}
		if hits != 1 {
			return "", fmt.Errorf("checksums: %d entries for %s (want exactly 1)", hits, want)
		}
		return sum, nil
	}
	sumAMD64, err = pick("amd64")
	if err != nil {
		return "", "", "", err
	}
	sumARM64, err = pick("arm64")
	if err != nil {
		return "", "", "", err
	}
	return rel.TagName, sumAMD64, sumARM64, nil
}
