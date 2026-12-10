package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/javimartin/pi-autopilot/internal/autopilot"
)

// Version is the build-time semver string. It defaults to "dev" and is meant
// to be overridden at release time with:
//
//	go build -ldflags "-X main.Version=v1.2.3" ./cmd/pi-autopilot
//
// The release workflow (release.yml) extracts the SemVer from the published
// tag and injects it this way, so the running binary always reports the
// version of the tag it was built from. The `version` action prints this plus
// the build target (GOOS/GOARCH) so a cross-compiled linux/arm64 binary proves
// it runs on its host (issue #9, AC-1).
var Version = "dev"

// Commit is the build-time source commit (full SHA). It defaults to "unknown"
// and is meant to be overridden at release time with:
//
//	go build -ldflags "-X main.Commit=$SHA" ./cmd/pi-autopilot
//
// The release workflow injects the commit the tag points at so the running
// binary reports not just its version but its exact source revision
// (issue #13, AC-2).
var Commit = "unknown"

// versionReport renders the `version` subcommand output: the version, the
// source commit, and the build target (GOOS/GOARCH). Pure function so it can
// be unit-tested with default values (issue #13, AC-2).
func versionReport() string {
	return fmt.Sprintf("pi-autopilot %s\ncommit=%s\nGOOS=%s GOARCH=%s\n",
		Version, Commit, runtime.GOOS, runtime.GOARCH)
}

func usage() {
	fmt.Fprintln(os.Stderr, "Usage: pi-autopilot <run|triage|status|doctor|setup|discover-chat|service|container|bump|version|projectRegistry|research> -config /path/config.yaml [options]")
	fmt.Fprintln(os.Stderr, "  run: optional -once to process one issue then exit")
	fmt.Fprintln(os.Stderr, "  triage: plan the issue queue once and print the order without executing")
	fmt.Fprintln(os.Stderr, "  status: show durable state without contacting Pi or GitHub")
	fmt.Fprintln(os.Stderr, "  metrics [issue]: print read-only complexity/risk outcome metrics (issue #127) as JSON; no argument exports every issue with durable records; no inference, no writes")
	fmt.Fprintln(os.Stderr, "  compaction-benchmark: print the offline adaptive-compaction-policy benchmark (issue #141); no network, no inference")
	fmt.Fprintln(os.Stderr, "  prefix-cache-benchmark: print the offline prefix-cache stability benchmark (issue #142); no network, no inference")
	fmt.Fprintln(os.Stderr, "  repo-search <dir> <query...>: deterministic repository index search (issue #143); offline, no inference")
	fmt.Fprintln(os.Stderr, "  knowledge-cache-benchmark: print the offline repository knowledge cache benchmark (issue #144); no network, no inference")
	fmt.Fprintln(os.Stderr, "  deterministic-calls-benchmark: print the offline zero-inference transition report (issue #145)")
	fmt.Fprintln(os.Stderr, "  delivery-benchmark: print the offline paired baseline/optimized delivery benchmark (issue #146); replay-only, zero spend")
	fmt.Fprintln(os.Stderr, "  context-benchmark: print the offline structured-context-artifact benchmark (issue #140); no network, no inference")
	fmt.Fprintln(os.Stderr, "  tool-benchmark: print the offline bounded-tool-output benchmark (issue #139); no network, no inference")
	fmt.Fprintln(os.Stderr, "  tool-output get|meta: retrieve stored tool-output artifacts on demand (issue #139): --scope --name [--from --to --filter]; read-only and size bounded")
	fmt.Fprintln(os.Stderr, "  prompt-benchmark: print the offline prompt/tool fixed-overhead benchmark (issue #138); no config, no network, no inference")
	fmt.Fprintln(os.Stderr, "  context-audit: print an offline context-growth and token-hotspot report (issue #135) from usage.jsonl + session logs; read-only, counts only (no prompts/arguments), no inference (-attribution also prints the issue #136 token attribution report)")
	fmt.Fprintln(os.Stderr, "  doctor: check local binaries and registered Pi models; with web_research.enabled also probes web provider connectivity/auth/schema and Pi registration (unavailable = failure, degraded = WARNING) (--brief: PATH-only, no auth/endpoints/model, fully offline)")
	fmt.Fprintln(os.Stderr, "  setup: sync the managed (isolated) Pi installation from config.yaml and validate it")
	fmt.Fprintln(os.Stderr, "  discover-chat: show Telegram chat IDs after sending /start to your bot")
	fmt.Fprintln(os.Stderr, "  service <install|uninstall|start|stop|restart|status>: manage the user-level system service (launchd or systemd user); -dry-run renders everything without applying")
	fmt.Fprintln(os.Stderr, "  container <install|uninstall|start|stop|restart|status|update|rollback>: manage the rootless Podman Quadlet container deployment (Linux only); -dry-run renders without applying; -image sets the container image ref (install/update)")
	fmt.Fprintln(os.Stderr, "  bump: bump SemVer version for new main commit")
	fmt.Fprintln(os.Stderr, "  version: print the version, source commit, and GOOS/GOARCH (zero dependencies, no config)")
	fmt.Fprintln(os.Stderr, "  projectRegistry <add|start|stop|remove|list|inspect|priority|scheduler> [args]: manage the runtime project registry without restarting (issue #23; priority/scheduler from issue #121); takes the supervisor lock; -json for machine-readable output")
	fmt.Fprintln(os.Stderr, "  research <search|fetch> <query|url>: run the native web research stack standalone (issue #49, AC-7); requires web_research.enabled: true; -json output")
	fmt.Fprintln(os.Stderr, "  -project <id>: select a project from a multi-project config (issue #18)")
}

// runMode decides how `run` executes a config (issue #19): a multi-project
// config without a -project selection runs the whole registry under one
// Supervisor ("supervisor"); legacy configs and multi configs narrowed by
// -project run a single App ("single"). Pure so the routing decision is
// unit-testable without a Telegram token or git/gh/pi on PATH.
func runMode(cfg autopilot.Config, project string) string {
	if len(cfg.Projects) > 0 && project == "" {
		return "supervisor"
	}
	return "single"
}

// runProjectRegistry implements the `projectRegistry` subcommand (issue #23,
// AC-5): registry add/start/stop/remove/list/inspect without restarting
// Autopilot. It takes the supervisor lock non-blockingly (AcquireRegistryLock)
// and runs the same Registry ops the Supervisor uses, with a nil runner seam:
// ops persist the durable file atomically; a running Supervisor picks up
// lifecycle changes on its next mutation (or the operator /starts via the bot).
// config.yaml is never read or written except as the static definition source.
func runProjectRegistry(cfg autopilot.Config, args []string, jsonOut bool) error {
	lock, err := autopilot.AcquireRegistryLock(cfg)
	if err != nil {
		return err
	}
	defer lock.Close()
	reg, err := autopilot.LoadRegistry(cfg, nil)
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0 || args[0] == "list":
		return printRegistryList(reg.List(), jsonOut)
	case args[0] == "add":
		if len(args) != 3 {
			return fmt.Errorf("usage: projectRegistry add <alias> <owner/repo>")
		}
		if err := reg.Add(autopilot.RegistryEntry{ID: args[1], Repo: args[2]}); err != nil {
			return err
		}
		fmt.Printf("Added project %s (repo %s)\n", args[1], args[2])
	case args[0] == "start":
		if len(args) != 2 {
			return fmt.Errorf("usage: projectRegistry start <project-id>")
		}
		if err := reg.Start(args[1]); err != nil {
			return err
		}
		fmt.Printf("Started project %s\n", args[1])
	case args[0] == "stop":
		if len(args) != 2 {
			return fmt.Errorf("usage: projectRegistry stop <project-id>")
		}
		if err := reg.Stop(args[1]); err != nil {
			return err
		}
		fmt.Printf("Stopped project %s (state kept)\n", args[1])
	case args[0] == "remove":
		if len(args) != 2 && len(args) != 3 {
			return fmt.Errorf("usage: projectRegistry remove <project-id> [purge]")
		}
		purge := len(args) == 3 && args[2] == "purge"
		if len(args) == 3 && !purge {
			return fmt.Errorf("unknown remove option %q (expected purge)", args[2])
		}
		if err := reg.Remove(args[1], purge); err != nil {
			return err
		}
		if purge {
			fmt.Printf("Removed project %s (state tree deleted, tombstone kept)\n", args[1])
		} else {
			fmt.Printf("Removed project %s (archived, state kept)\n", args[1])
		}
	case args[0] == "inspect":
		if len(args) != 2 {
			return fmt.Errorf("usage: projectRegistry inspect <project-id>")
		}
		e, ok := reg.Inspect(args[1])
		if !ok {
			return fmt.Errorf("unknown project %q", args[1])
		}
		if jsonOut {
			data, err := json.MarshalIndent(e, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(data))
			return nil
		}
		state := e.State
		if state == "" {
			state = "active"
		}
		fmt.Printf("Project %s: state=%s origin=%s repo=%s\n", e.ID, state, e.Origin, e.Repo)
	case args[0] == "priority":
		return runRegistryPriority(reg, cfg, args[1:], jsonOut)
	case args[0] == "scheduler":
		return runRegistryScheduler(reg, cfg, args[1:], jsonOut)
	default:
		return fmt.Errorf("unknown projectRegistry action %q (add|start|stop|remove|list|inspect|priority|scheduler)", args[0])
	}
	return nil
}

// runRegistryPriority implements `projectRegistry priority [<id> <int|reset>]`
// (issue #121): no arguments print the effective priorities in drain order;
// with an id the runtime override is validated and persisted atomically
// (invalid ids or priorities change nothing). CLI changes apply on the next
// supervisor start — the lock is held by a running supervisor.
func runRegistryPriority(reg *autopilot.Registry, cfg autopilot.Config, args []string, jsonOut bool) error {
	if len(args) == 0 {
		overrides := map[string]int{}
		for _, e := range reg.List() {
			if e.PriorityOverride != nil {
				overrides[e.ID] = *e.PriorityOverride
			}
		}
		ids := make([]string, 0, len(cfg.Projects))
		for _, p := range cfg.Projects {
			ids = append(ids, p.ID)
		}
		ids = append(ids, reg.ActiveIDs()...)
		seen := map[string]bool{}
		uniq := ids[:0]
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				uniq = append(uniq, id)
			}
		}
		order := autopilot.DrainOrder(uniq, func(id string) int {
			if p, ok := overrides[id]; ok {
				return p
			}
			for _, proj := range cfg.Projects {
				if proj.ID == id {
					return proj.Priority
				}
			}
			return 0
		})
		if jsonOut {
			data, err := json.MarshalIndent(map[string]any{
				"scheduler_override": reg.SchedulerMode(),
				"drain_order":        order,
				"overrides":          overrides,
			}, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(data))
			return nil
		}
		parts := make([]string, 0, len(order))
		for _, id := range order {
			mark := ""
			if _, ok := overrides[id]; ok {
				mark = " (override)"
			}
			parts = append(parts, fmt.Sprintf("%s(prio %d%s)", id, func() int {
				for _, p := range cfg.Projects {
					if p.ID == id {
						return p.Priority
					}
				}
				return 0
			}(), mark))
		}
		fmt.Println("Drain order: " + strings.Join(parts, " > "))
		fmt.Println("Set with: projectRegistry priority <id> <int|reset>")
		return nil
	}
	if len(args) != 2 {
		return fmt.Errorf("usage: projectRegistry priority [<project-id> <int -1000..1000|reset>]")
	}
	id, val := args[0], args[1]
	if val == "reset" {
		if err := reg.SetPriority(id, 0, true); err != nil {
			return err
		}
		fmt.Printf("Priority override cleared for %s (configured priority applies)\n", id)
		return nil
	}
	prio, err := strconv.Atoi(val)
	if err != nil {
		return fmt.Errorf("invalid priority %q (use an integer in -1000..1000 or 'reset')", val)
	}
	if err := reg.SetPriority(id, prio, false); err != nil {
		return err
	}
	fmt.Printf("Priority override for %s set to %d (applies on the next supervisor start)\n", id, prio)
	return nil
}

// runRegistryScheduler implements `projectRegistry scheduler [<parallel|
// priority_drain|default>]` (issue #121): no argument reports the effective
// mode; with a mode the durable override is persisted. Invalid modes are
// refused without any change. A running supervisor holds the registry lock,
// so CLI switches take effect on the next start (use /scheduler in the bot
// for a live switch).
func runRegistryScheduler(reg *autopilot.Registry, cfg autopilot.Config, args []string, jsonOut bool) error {
	eff := reg.SchedulerMode()
	src := "config.yaml"
	if eff == "" {
		eff = cfg.Scheduler.Strategy
		if eff == "" {
			eff = "parallel"
		}
	} else {
		src = "runtime override"
	}
	if len(args) == 0 {
		if jsonOut {
			data, err := json.MarshalIndent(map[string]string{"mode": eff, "source": src}, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(data))
			return nil
		}
		fmt.Printf("Scheduler mode: %s (%s)\n", eff, src)
		fmt.Println("Set with: projectRegistry scheduler <parallel|priority_drain|default>")
		return nil
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: projectRegistry scheduler [<parallel|priority_drain|default>]")
	}
	mode := args[0]
	if mode == "default" {
		mode = ""
	}
	if err := reg.SetSchedulerMode(mode); err != nil {
		return err
	}
	shown := mode
	if shown == "" {
		shown = "default (config.yaml applies)"
	}
	fmt.Printf("Scheduler mode set to %q (applies on the next supervisor start)\n", shown)
	return nil
}

// researchGateError is the default-off gate for the `research` commands
// (issue #49, AC-1): a disabled feature refuses with a bounded message. It
// returns the error main() reports via log.Fatal; a nil error lets the
// subcommand proceed. Pure so the gate decision is unit-testable (issue #55,
// AC-1) — main() keeps the log.Fatal mapping, the CLI behavior is unchanged.
func researchGateError(cfg autopilot.Config) error {
	if !cfg.WebResearch.Enabled {
		return errors.New("web_research is disabled in config.yaml (set web_research.enabled: true to use research commands)")
	}
	return nil
}

// runResearch implements the `research` subcommand dispatch (issue #49, AC-7;
// issue #55, AC-1): `research search <query>` runs ResearchSearch and
// `research fetch <url>` runs ResearchFetch, returning the bounded report so
// the CLI output is unit-testable (main() marshals and prints it). Malformed
// input returns a usage error (main() maps it to usage() + os.Exit(2));
// provider failures carry the bounded research failure class (main() maps
// them to log.Fatal, exit 1).
func runResearch(ctx context.Context, cfg autopilot.Config, args []string) (*autopilot.ResearchReport, error) {
	switch {
	case len(args) == 2 && args[0] == "search":
		return autopilot.ResearchSearch(ctx, cfg, args[1])
	case len(args) == 2 && args[0] == "fetch":
		return autopilot.ResearchFetch(ctx, cfg, args[1])
	default:
		return nil, fmt.Errorf("usage: pi-autopilot research <search|fetch> <query|url>")
	}
}

// printRegistryList renders the durable registry records (issue #23, AC-5).
// With -json the records marshal exactly as persisted (api_key already
// redacted); without it one human-readable line per record.
func printRegistryList(entries []autopilot.RegistryEntry, jsonOut bool) error {
	if jsonOut {
		data, err := json.MarshalIndent(entries, "", "  ")
		if err != nil {
			return err
		}
		fmt.Println(string(data))
		return nil
	}
	if len(entries) == 0 {
		fmt.Println("Registry: no durable records (the static config defines the effective view)")
		return nil
	}
	for _, e := range entries {
		state := e.State
		if state == "" {
			state = "active"
		}
		fmt.Printf("%s: state=%s origin=%s repo=%s\n", e.ID, state, e.Origin, e.Repo)
	}
	return nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	action := os.Args[1]
	flags := flag.NewFlagSet(action, flag.ExitOnError)
	configPath := flags.String("config", "config.yaml", "YAML configuration")
	project := flags.String("project", "", "Select a project from a multi-project config (issue #18)")
	once := flags.Bool("once", false, "Stop after the active issue is merged (run only)")
	jsonOut := flags.Bool("json", false, "projectRegistry: machine-readable output")
	brief := flags.Bool("brief", false, "PATH-only diagnosis (doctor): platform + git/gh/pi presence; no auth, endpoints or model")
	dryRun := flags.Bool("dry-run", false, "service/container install/uninstall: render and print all changes without applying them")
	attribution := flags.Bool("attribution", false, "context-audit: also print the token attribution report (issue #136) from attribution.jsonl")
	image := flags.String("image", "", "container image ref (container install/update)")
	if err := flags.Parse(os.Args[2:]); err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	token := os.Getenv("PI_AUTOPILOT_TELEGRAM_TOKEN")

	if action == "version" {
		// Zero dependencies: no config read, no network, no credentials.
		// Prints the version, the source commit and the build target so a
		// linux/arm64 build proves it runs on its host (issue #9, AC-1) and an
		// operator can inspect the exact source revision (issue #13, AC-2).
		fmt.Print(versionReport())
		return
	}

	if action == "doctor" && *brief {
		// PATH-only launch smoke (issue #9, AC-1): no config required (brief
		// doctor never reads credentials, auth, endpoints or a model), no
		// network. A bare linux/arm64 host starts and self-diagnoses even with
		// no config file present.
		fmt.Println(strings.TrimSpace(autopilot.DoctorBrief(ctx, autopilot.Config{})))
		return
	}

	if action == "discover-chat" {
		if token == "" {
			log.Fatal("PI_AUTOPILOT_TELEGRAM_TOKEN is not configured")
		}
		t := autopilot.NewTelegram(token, 0)
		ids, err := t.DiscoverChatIDs(ctx)
		if err != nil {
			log.Fatal(err)
		}
		if len(ids) == 0 {
			fmt.Println("No messages yet: send /start to your own Telegram bot and retry.")
			return
		}
		fmt.Println("Chat IDs seen by your bot (copy only your own/private chat ID into config.yaml):")
		for _, id := range ids {
			fmt.Println(id)
		}
		return
	}

	if action == "service" {
		sub := "help"
		if len(os.Args) > 2 && !strings.HasPrefix(os.Args[2], "-") {
			sub = os.Args[2]
		}
		var (
			out string
			err error
		)
		switch sub {
		case "install":
			if token == "" {
				log.Fatal("PI_AUTOPILOT_TELEGRAM_TOKEN is required for service install; it is stored owner-only in state_dir/service-secrets.env for unattended runs")
			}
			absolutePath, err := filepath.Abs(*configPath)
			if err != nil {
				log.Fatal(err)
			}
			cfg, err := autopilot.ReadConfig(absolutePath)
			if err != nil {
				log.Fatal(err)
			}
			if *dryRun {
				out, err = autopilot.ServiceInstallDryRun(cfg, token)
			} else {
				out, err = autopilot.ServiceInstall(cfg, token)
			}
		case "uninstall":
			// Best-effort: load config so the owner-only secret file and runner
			// under state_dir are also removed; absence of the config is fine
			// (the fixed-path unit is still removed).
			var cfg autopilot.Config
			if absolutePath, err := filepath.Abs(*configPath); err == nil {
				cfg, _ = autopilot.ReadConfig(absolutePath)
			}
			if *dryRun {
				out, err = autopilot.ServiceUninstallDryRun(cfg)
			} else {
				out, err = autopilot.ServiceUninstall(cfg)
			}
		case "start":
			out, err = autopilot.ServiceStart()
		case "stop":
			out, err = autopilot.ServiceStop()
		case "restart":
			out, err = autopilot.ServiceRestart()
		case "status", "":
			out, err = autopilot.ServiceStatus()
		default:
			usage()
			os.Exit(2)
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(out)
		return
	}

	if action == "container" {
		sub := "help"
		if len(os.Args) > 2 && !strings.HasPrefix(os.Args[2], "-") {
			sub = os.Args[2]
		}
		var (
			out string
			err error
		)
		// Load the config (best-effort for uninstall/status; required for
		// install/update/rollback). The image ref is required for install/update.
		var cfg autopilot.Config
		switch sub {
		case "install":
			if *image == "" {
				log.Fatal("-image is required for container install (e.g. pi-autopilot:ci)")
			}
			absolutePath, err := filepath.Abs(*configPath)
			if err != nil {
				log.Fatal(err)
			}
			cfg, err = autopilot.ReadConfig(absolutePath)
			if err != nil {
				log.Fatal(err)
			}
			if *dryRun {
				out, err = autopilot.ContainerInstallDryRun(cfg, *image)
			} else {
				out, err = autopilot.ContainerInstall(cfg, *image)
			}
		case "uninstall":
			// Best-effort: load config so the image record under state_dir is
			// also removed; absence of the config is fine (the fixed-path unit
			// is still removed).
			if absolutePath, err := filepath.Abs(*configPath); err == nil {
				cfg, _ = autopilot.ReadConfig(absolutePath)
			}
			if *dryRun {
				out, err = autopilot.ContainerUninstallDryRun(cfg)
			} else {
				out, err = autopilot.ContainerUninstall(cfg)
			}
		case "start":
			out, err = autopilot.ContainerStart()
		case "stop":
			out, err = autopilot.ContainerStop()
		case "restart":
			out, err = autopilot.ContainerRestart()
		case "status", "":
			// Best-effort: the lock probe needs the state dir from the config;
			// absence of the config still reports the unit state.
			if absolutePath, err := filepath.Abs(*configPath); err == nil {
				cfg, _ = autopilot.ReadConfig(absolutePath)
			}
			out, err = autopilot.ContainerStatus(cfg)
		case "update":
			if *image == "" {
				log.Fatal("-image is required for container update (e.g. pi-autopilot:ci)")
			}
			absolutePath, err := filepath.Abs(*configPath)
			if err != nil {
				log.Fatal(err)
			}
			cfg, err = autopilot.ReadConfig(absolutePath)
			if err != nil {
				log.Fatal(err)
			}
			out, err = autopilot.ContainerUpdate(cfg, *image)
		case "rollback":
			absolutePath, err := filepath.Abs(*configPath)
			if err != nil {
				log.Fatal(err)
			}
			cfg, err = autopilot.ReadConfig(absolutePath)
			if err != nil {
				log.Fatal(err)
			}
			out, err = autopilot.ContainerRollback(cfg)
		default:
			usage()
			os.Exit(2)
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(out)
		return
	}

	if action == "compaction-benchmark" {
		// Adaptive compaction policy benchmark (issue #141): offline,
		// fake-clock comparison of no/early/late/cloud compaction policies.
		// No network, no inference.
		fmt.Print(autopilot.FormatCompactionBenchmark())
		return
	}

	if action == "prefix-cache-benchmark" {
		// Prefix-cache stability benchmark (issue #142): offline, deterministic
		// legacy-dynamic-first vs stable-prefix-first token/cost comparison.
		// No network, no inference.
		fmt.Print(autopilot.FormatPrefixCacheBenchmark(autopilot.PrefixCacheBenchmarkInput{
			Requests:               8,
			StablePrefixTokens:     6000,
			DynamicTokens:          2000,
			GrowthPerRequest:       1500,
			CompactionAfterRequest: 5,
			BaseMicroPerMTok:       3_000_000,
			Provider:               "anthropic",
		}))
		return
	}

	if action == "repo-search" {
		// Deterministic repository index search (issue #143): offline, no
		// network, no inference. Usage: repo-search <dir> <query words...>
		if len(os.Args) < 4 {
			log.Fatal("usage: pi-autopilot repo-search <dir> <query words...>")
		}
		idx, err := autopilot.BuildRepoIndex(os.Args[2], autopilot.RepoIndexConfig{Version: autopilot.RepoIndexVersion})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Print(autopilot.FormatRepoIndexBenchmark(idx, strings.Join(os.Args[3:], " ")))
		return
	}

	if action == "knowledge-cache-benchmark" {
		// Repository knowledge cache benchmark (issue #144): offline,
		// deterministic repeated-read vs full re-read report. No network,
		// no inference.
		fmt.Print(autopilot.FormatKnowledgeCacheBenchmark("bench-session"))
		return
	}

	if action == "deterministic-calls-benchmark" {
		// Deterministic-calls benchmark (issue #145): offline invocation
		// count + net cost report with equivalent delivery gates.
		fmt.Print(autopilot.FormatDeterministicCallsBenchmark())
		return
	}

	if action == "delivery-benchmark" {
		// Paired delivery benchmark (issue #146): offline replay-only
		// deterministic projection report pinned to the current checkout.
		// No network, no inference, zero spend. Real trials require
		// delivery_bench.allow_real_trials and stay budgeted.
		fmt.Print(autopilot.FormatDeliveryBenchmarkReport(nil))
		return
	}

	if action == "context-benchmark" {
		// Structured context artifact benchmark (issue #140): offline,
		// deterministic legacy-concatenation vs structured-artifact report.
		// No network, no inference.
		fmt.Print(autopilot.FormatContextArtifactBenchmark())
		return
	}

	if action == "tool-benchmark" {
		// Bounded tool-output benchmark (issue #139): offline, deterministic
		// cumulative-context comparison. No network, no inference.
		fmt.Print(autopilot.FormatToolOutputBenchmark())
		return
	}

	if action == "tool-output" {
		// On-demand retrieval of a stored tool-output artifact
		// (issue #139): `tool-output get|meta --scope S --name N` with
		// optional --from/--to line range and --filter. Read-only, size
		// bounded, path-contained.
		rest := flags.Args()
		if len(rest) == 0 {
			log.Fatal("usage: pi-autopilot tool-output get|meta --config config.yaml --scope SCOPE --name NAME [--from N --to M --filter TEXT]")
		}
		sub := rest[0]
		scope := flags.String("scope", "", "artifact scope (single path segment, e.g. issue-123)")
		name := flags.String("name", "", "artifact name")
		from := flags.Int("from", 0, "first line (1-based, inclusive)")
		to := flags.Int("to", 0, "last line (inclusive; 0 = end)")
		filter := flags.String("filter", "", "keep only lines containing this text")
		cfg, cerr := autopilot.ReadConfig(*configPath)
		if cerr != nil {
			log.Fatal(cerr)
		}
		if sub == "meta" {
			meta, merr := autopilot.ToolOutputMeta(cfg, *scope, *name)
			if merr != nil {
				log.Fatal(merr)
			}
			fmt.Printf("source=%s digest=sha256:%s bytes=%d lines=%d exit=%d created=%s capped=%t\n",
				meta.Source, meta.Digest, meta.Bytes, meta.Lines, meta.ExitCode, meta.CreatedAt, meta.Capped)
			return
		}
		if sub != "get" {
			log.Fatalf("unknown tool-output subcommand %q (want get|meta)", sub)
		}
		out, gerr := autopilot.FetchToolOutputArtifact(cfg, autopilot.FetchToolOutputRequest{
			Scope: *scope, Name: *name, FromLine: *from, ToLine: *to, Filter: *filter,
		})
		if gerr != nil {
			log.Fatal(gerr)
		}
		fmt.Print(out)
		return
	}

	if action == "prompt-benchmark" {
		// Prompt & tool overhead benchmark (issue #138): offline,
		// deterministic per-phase fixed-overhead report. No network, no
		// model calls, no repo content — runs without any config.
		fmt.Print(autopilot.FormatPromptBenchmark())
		return
	}

	if action == "context-audit" {
		// Context-growth audit (issue #135): offline, read-only report over
		// the durable telemetry (usage.jsonl + raw session logs). Counts
		// only — no prompt text, tool arguments or repository content. It
		// needs ONLY state_dir, so it runs with a partial config and never
		// requires models, Telegram credentials or network access.
		stateDir, cerr := autopilot.ReadAuditStateDir(*configPath)
		if cerr != nil {
			log.Fatal(cerr)
		}
		report, cerr := autopilot.AuditContextGrowth(stateDir)
		if cerr != nil {
			log.Fatal(cerr)
		}
		fmt.Print(autopilot.FormatContextAudit(report))
		if *attribution {
			// Token attribution export (issue #136): per-role and
			// per-project hotspot ranking from attribution.jsonl.
			records, lerr := autopilot.LoadAttribution(autopilot.AttributionLogPath(autopilot.Config{StateDir: stateDir}))
			if lerr != nil {
				log.Fatal(lerr)
			}
			fmt.Print(autopilot.FormatAttributionReport(autopilot.BuildAttributionReport(records)))
		}
		return
	}

	absolutePath, err := filepath.Abs(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	cfg, err := autopilot.ReadConfig(absolutePath)
	if err != nil {
		log.Fatal(err)
	}

	// projectRegistry (issue #23, AC-5): one-shot registry mutation/add/list/
	// inspect. It takes the supervisor lock NON-BLOCKINGLY (a running
	// supervisor owns it exclusively), so it can never interleave a file
	// mutation and no restart is required. config.yaml is never rewritten.
	if action == "projectRegistry" {
		if err := runProjectRegistry(cfg, flags.Args(), *jsonOut); err != nil {
			log.Fatal(err)
		}
		return
	}

	// run: multi-project without a selection runs the whole registry under one
	// Supervisor (issue #19). This must happen BEFORE SelectProject, because
	// SelectProject fails closed when >1 projects are enabled and no id is
	// given (the #18 "cannot auto-select" rule) — run widens that rule only for
	// itself (plan §3). Legacy configs and multi configs narrowed by -project
	// keep the single-App path below.
	if action == "run" {
		if token == "" {
			log.Fatal("PI_AUTOPILOT_TELEGRAM_TOKEN is required for supervised unattended mode")
		}
		if runMode(cfg, *project) == "supervisor" {
			sup, err := autopilot.NewSupervisor(cfg, token)
			if err != nil {
				log.Fatal(err)
			}
			defer sup.Close()
			if err := sup.Work(ctx, false); err != nil && err != context.Canceled {
				log.Fatal(err)
			}
			return
		}
	}

	// Multi-project selection (issue #18): SelectProject handles both legacy
	// (no projects: identity) and multi mode (materialize one project).
	eff, err := cfg.SelectProject(*project)
	if err != nil {
		log.Fatal(err)
	}
	cfg = eff

	switch action {
	case "triage":
		app, err := autopilot.NewApp(cfg, token)
		if err != nil {
			log.Fatal(err)
		}
		defer app.Close()
		report, err := app.PlanTasks(ctx)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(report)
	case "status":
		state, err := autopilot.LoadState(filepath.Join(cfg.StateDir, "state.json"), cfg)
		if err != nil {
			log.Fatal(err)
		}
		projectID := cfg.SelectedProjectID
		if projectID == "" {
			projectID = "default"
		}
		fmt.Printf("Project: %s\nRepository: %s\nIssue: #%d %s\nStage: %s\nPaused: %t\nError: %s\nUpdated: %s\n",
			projectID, cfg.Repo, state.Issue.Number, state.Issue.Title, state.Phase, state.Paused, state.LastError, state.UpdatedAt.Format(time.RFC3339))
		// Coordination section (issue #24, AC-1/AC-5): secret-free instance and
		// store state for distributed configs; absent (byte-identical) in
		// standalone mode.
		if cfg.Coordination.Enabled() {
			line := "Coordination: distributed, store: " + cfg.Coordination.Store.Path
			idFile := cfg.Coordination.IdentityFile
			if idFile == "" {
				idFile = filepath.Join(cfg.StateDir, "instance.json")
			}
			if id, err := autopilot.LoadIdentityReadOnly(idFile); err == nil {
				line += ", instance " + id.ID
			}
			fmt.Println(line)
		}
	case "doctor":
		if token == "" {
			fmt.Println("WARNING: Telegram token is not set; interactive Telegram control is disabled.")
		}
		out, err := autopilot.Doctor(ctx, cfg)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(strings.TrimSpace(out))
	case "metrics":
		// Complexity outcome metrics (issue #127): read-only JSON export —
		// ratings, routing, accounting and outcome; no source code, no
		// prompts, no secrets. No argument exports every issue with durable
		// records; one argument exports that issue.
		state, err := autopilot.LoadState(filepath.Join(cfg.StateDir, "state.json"), cfg)
		if err != nil {
			log.Fatal(err)
		}
		issues := autopilot.ListMetricIssues(cfg)
		if flags.NArg() > 0 {
			n, cerr := strconv.Atoi(flags.Arg(0))
			if cerr != nil || n <= 0 {
				usage()
				os.Exit(2)
			}
			issues = []int{n}
		}
		if len(issues) == 0 {
			fmt.Println("[]")
			return
		}
		reports := make([]autopilot.IssueMetrics, 0, len(issues))
		for _, n := range issues {
			m, mErr := autopilot.BuildIssueMetrics(cfg, state, n)
			if mErr != nil {
				log.Fatal(mErr)
			}
			reports = append(reports, m)
		}
		data, mErr := json.MarshalIndent(reports, "", "  ")
		if mErr != nil {
			log.Fatal(mErr)
		}
		fmt.Println(string(data))
	case "setup":
		// Idempotent: regenerating identical config.yaml bytes leaves the
		// managed registry untouched; a previous registry is backed up to
		// models.json.bak before any rewrite.
		if err := autopilot.SyncManagedPi(cfg); err != nil {
			log.Fatal(err)
		}
		out, err := autopilot.ManagedDoctor(ctx, cfg)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("Managed Pi installation synced.")
		fmt.Println(strings.TrimSpace(out))
	case "research":
		// Native web research direct entrypoint (issue #49, AC-7):
		// `pi-autopilot research search <query>` and `research fetch <url>`
		// exercise the Go research stack (router + provider + secure fetch)
		// standalone — no Pi session, no sidecar, no Telegram. Fails closed
		// when the feature is disabled (default-off contract, AC-1). The
		// dispatch itself is runResearch (issue #55, AC-1): gate, usage and
		// provider errors map to the same log.Fatal/os.Exit codes as before.
		if gErr := researchGateError(cfg); gErr != nil {
			log.Fatal(gErr)
		}
		report, rErr := runResearch(ctx, cfg, flags.Args())
		if rErr != nil {
			if strings.Contains(rErr.Error(), "usage:") {
				usage()
				os.Exit(2)
			}
			log.Fatal(rErr)
		}
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(string(data))
	case "run":
		if token == "" {
			log.Fatal("PI_AUTOPILOT_TELEGRAM_TOKEN is required for supervised unattended mode")
		}
		app, err := autopilot.NewApp(cfg, token)
		if err != nil {
			log.Fatal(err)
		}
		defer app.Close()
		if err := app.Work(ctx, *once); err != nil && err != context.Canceled {
			log.Fatal(err)
		}
	default:
		usage()
		os.Exit(2)
	}
}
