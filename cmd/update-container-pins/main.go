// update-container-pins keeps container/pins.yaml (the canonical manifest)
// and the Containerfile ARG pins in sync (issue #151).
//
// Modes:
//
//	--check          offline consistency + format validation (CI-safe, no
//	                 network). Fails on drift between manifest and
//	                 Containerfile.
//	--update [all|gh|go]
//	                 resolves OFFICIAL upstream checksum manifests
//	                 (cli/cli gh_<ver>_checksums.txt, go.dev/dl JSON),
//	                 updates the manifest and rewrites the Containerfile
//	                 ARG pins atomically. Never accepts hashes computed
//	                 from downloaded archives. Aborts on missing/ambiguous
//	                 checksums, unsupported arches, network errors or
//	                 major-version jumps — no partial updates ever.
//
// Usage:
//
//	go run ./cmd/update-container-pins --check
//	go run ./cmd/update-container-pins --update all
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/javimartin/pi-autopilot/internal/containerpins"
)

func main() {
	check := flag.Bool("check", false, "offline consistency check (no network)")
	update := flag.String("update", "", "update pins: all|gh|go (network)")
	dir := flag.String("dir", ".", "repository root")
	flag.Parse()

	root, err := filepath.Abs(*dir)
	if err != nil {
		log.Fatal(err)
	}
	manifestPath := filepath.Join(root, "container", "pins.yaml")
	containerfilePath := filepath.Join(root, "Containerfile")

	m, err := containerpins.LoadManifest(manifestPath)
	if err != nil {
		log.Fatal(err)
	}

	if *check {
		data, err := os.ReadFile(containerfilePath)
		if err != nil {
			log.Fatal(err)
		}
		problems := containerpins.SyncCheck(m, string(data))
		if len(problems) > 0 {
			for _, p := range problems {
				fmt.Fprintln(os.Stderr, "drift:", p)
			}
			log.Fatalf("container pins: %d drift(s) between manifest and Containerfile", len(problems))
		}
		fmt.Println("container pins: manifest and Containerfile are in sync")
		return
	}

	target := *update
	if target == "" {
		log.Fatal("usage: update-container-pins --check | --update all|gh|go")
	}
	fetcher := containerpins.HTTPFetcher{}
	switch target {
	case "gh":
		old := m.GHVersion
		next, amd, arm, err := containerpins.UpdateGH(fetcher, m.GHVersion)
		if err != nil {
			log.Fatal(err)
		}
		m.GHVersion, m.GHSHA256AMD64, m.GHSHA256ARM64 = next, amd, arm
		fmt.Printf("gh: %s -> %s (both arch checksums replaced)\n", old, next)
	case "go":
		old := m.GoVersion
		next, amd, arm, err := containerpins.UpdateGo(fetcher, m.GoVersion)
		if err != nil {
			log.Fatal(err)
		}
		// The builder image tag must carry the new Go version too; verify
		// the tag exists on Docker Hub before rewriting (fail closed).
		newBuilder := "golang:" + next + "-bookworm"
		if _, err := fetcher.Get("https://hub.docker.com/v2/repositories/library/golang/tags/" + next + "-bookworm"); err != nil {
			log.Fatalf("go builder tag %s unavailable upstream: %v", newBuilder, err)
		}
		m.GoVersion, m.GoSHA256AMD64, m.GoSHA256ARM64 = next, amd, arm
		m.GoBuilderImage = newBuilder
		fmt.Printf("go: %s -> %s (both arch checksums + builder tag updated)\n", old, next)
	case "all":
		log.Fatal("use separate --update gh / --update go runs; each rewrite is atomic and reviewable on its own")
	default:
		log.Fatalf("unknown update target %q", target)
	}

	if err := containerpins.Validate(m); err != nil {
		log.Fatal(err)
	}
	if err := containerpins.SaveManifest(manifestPath, m); err != nil {
		log.Fatal(err)
	}
	if err := containerpins.ApplyManifest(containerfilePath, m); err != nil {
		log.Fatal(err)
	}
	// Re-verify sync after the atomic rewrite (fail closed on any drift).
	data, err := os.ReadFile(containerfilePath)
	if err != nil {
		log.Fatal(err)
	}
	if problems := containerpins.SyncCheck(m, string(data)); len(problems) > 0 {
		for _, p := range problems {
			fmt.Fprintln(os.Stderr, "drift:", p)
		}
		log.Fatal("container pins: post-update drift detected")
	}
	fmt.Println("container pins: manifest + Containerfile updated; open a PR for review")
}
