//go:build gnob

// Command gnob is the build system of kevin.
//
// Build the binary one time:
//
//	go generate -C ./build -tags gnob .
//
// Then run a target from the repository root:
//
//	./build/gnob            # default target
//	./build/gnob -help      # list the targets
//	./build/gnob test
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

//go:generate go build -o gnob -tags gnob ./...

var (
	gnob     = GnobLib.Main
	makefile = GnobLib.Makefile
	cmd      = GnobLib.Cmd
	logger   = GnobLogger
)

// binaries are the commands that the build target compiles.
var binaries = []string{
	"./cmd/kevin",
	"./cmd/kevin-plugin-echo",
}

// protocPlugins are the code generators that buf runs. buf finds them on
// PATH.
var protocPlugins = []string{
	"google.golang.org/protobuf/cmd/protoc-gen-go",
	"google.golang.org/grpc/cmd/protoc-gen-go-grpc",
}

func main() {
	gnob.GoRebuildYourself("*.go")

	exe, err := os.Executable()
	if err != nil {
		logger.Error("[kevin:build] cannot locate the gnob binary", "error", err)
		os.Exit(1)
	}
	root := filepath.Dir(filepath.Dir(exe))
	if err = os.Chdir(root); err != nil {
		logger.Error("[kevin:build] cannot enter repository root", "error", err, "root", root)
		os.Exit(1)
	}

	mf := makefile.New(Default, Generate, Build, PackagePlugin, PublishEchoPlugin, Test, Integration, Lint, Fmt, Tidy, Clean, E2E, Coverage, RelayImage, ReleasePrepare, ReleasePublish, Docs, DocsServe, DocsCheck, GHPages)
	mf.Run(context.Background())
}

// run starts a command and connects the output to the terminal.
func run(ctx context.Context, extra GnobExecOption, name string, args ...string) error {
	opts := []GnobExecOption{
		cmd.WithStdout(os.Stdout),
		cmd.WithStderr(os.Stderr),
	}
	if extra != nil {
		opts = append(opts, extra)
	}
	return cmd.ExecOpt(ctx, cmd.ExecOptions(opts...), name, args...).Run()
}

// goRun runs a go subcommand.
func goRun(ctx context.Context, args ...string) error {
	return run(ctx, nil, "go", args...)
}

// tool runs a pinned tool from tools.mod.
func tool(ctx context.Context, args ...string) error {
	return goRun(ctx, append([]string{"tool", "-modfile=tools.mod"}, args...)...)
}

var Default = GnobMakeTarget{
	Name:     "default",
	Desc:     "build everything",
	LongDesc: "Runs the build target.",
	Default:  true,
	Body:     makefile.DependOnly("build"),
}

var Generate = GnobMakeTarget{
	Name: "generate",
	Desc: "run code generators",
	LongDesc: "Regenerates protos/pb from the proto, the templ components from the\n" +
		"templ files, and both families of reference doc page (per-plugin and\n" +
		"per-command) via gen-docs.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		// buf finds protoc-gen-go and protoc-gen-go-grpc on PATH. Thus the
		// pinned versions must be on PATH.
		args := append([]string{"build", "-modfile=tools.mod", "-o", "bin/"}, protocPlugins...)
		if err := goRun(ctx, args...); err != nil {
			return err
		}

		bin, err := filepath.Abs("bin")
		if err != nil {
			return err
		}
		if err = run(ctx,
			cmd.WithEnvVars(map[string]string{"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH")}),
			"go", "tool", "-modfile=tools.mod", "buf", "generate"); err != nil {
			return err
		}

		if err = tool(ctx, "templ", "generate"); err != nil {
			return err
		}

		if err = goRun(ctx, "run", "./cmd/gen-docs", "reference"); err != nil {
			return err
		}

		return goRun(ctx, "run", "./cmd/gen-docs", "commands")
	},
}

var Build = GnobMakeTarget{
	Name:     "build",
	Desc:     "build the binaries into bin/",
	LongDesc: "Builds kevin and every in-tree plugin into bin/.",
	Body: func(ctx context.Context, mf *GnobMakefile) error {
		if err := mf.Depend(ctx, "generate"); err != nil {
			return err
		}
		return goRun(ctx, append([]string{"build", "-o", "bin/"}, binaries...)...)
	},
}

// EchoPluginStageDir holds the staged kevin-plugin-echo entrypoint that
// PackagePlugin packs. kevin plugin pack tars its whole source directory, so
// the entrypoint is staged alone rather than packing bin/ itself, which
// holds every built binary. PublishEchoPlugin stages each platform's build
// the same way, under bin/echo.
const EchoPluginStageDir = "bin/pkg/echo"

var PackagePlugin = GnobMakeTarget{
	Name: "package-kevin-echo-plugin",
	Desc: "package kevin-plugin-echo as a file: source tar",
	LongDesc: "Packages bin/kevin-plugin-echo into bin/kevin-plugin-echo.tar.gz - a\n" +
		"worked example of the file: package format for a third-party plugin\n" +
		"author.",
	Body: func(ctx context.Context, mf *GnobMakefile) error {
		if err := mf.Depend(ctx, "build"); err != nil {
			return err
		}
		if err := stageFile("bin/kevin-plugin-echo", filepath.Join(EchoPluginStageDir, "kevin-plugin-echo")); err != nil {
			return err
		}
		return run(ctx, nil, "bin/kevin", "plugin", "pack", EchoPluginStageDir,
			"-o", "bin/kevin-plugin-echo.tar.gz",
			"--name", "echo",
			"--version", "v0.1.0",
			"--description", "Example Plugin 'echo'",
			"--entrypoint", "kevin-plugin-echo",
		)
	},
}

// echoPluginIndexVersionPattern matches a bare plugin index semver
// (X.Y.Z[-pre], no v prefix - see internal/plugins/index's version format),
// not releaseVersionPattern's vX.Y.Z, which is kevin's own release tag
// format.
var echoPluginIndexVersionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-.+)?$`)

// EchoPluginOCIRepo is the OCI repository PublishEchoPlugin pushes the echo
// plugin to.
const EchoPluginOCIRepo = "ghcr.io/kevin-env/kevin/plugin-echo"

// echoPluginPlatforms are the GOOS/GOARCH pairs PublishEchoPlugin builds the
// echo plugin for: the same ones .goreleaser.yaml builds kevin for.
var echoPluginPlatforms = [][2]string{
	{"linux", "amd64"},
	{"linux", "arm64"},
	{"darwin", "amd64"},
	{"darwin", "arm64"},
}

var PublishEchoPlugin = GnobMakeTarget{
	Name: "publish-echo-plugin",
	Desc: "publish a new echo plugin version to the local plugin index",
	LongDesc: "Usage: `./build/gnob publish-echo-plugin X.Y.Z`. Builds\n" +
		"kevin-plugin-echo vX.Y.Z for linux and darwin on amd64 and arm64.\n" +
		"Packs each build and signs all packages with one minisign call,\n" +
		"prompting for the key password once. Pushes each package to\n" +
		EchoPluginOCIRepo + ":X.Y.Z-<os>-<arch> using credentials from\n" +
		"docker login ghcr.io. Publishes the combined X.Y.Z tag with\n" +
		"kevin plugin manifest create. Adds and commits\n" +
		"plugins/echo/versions/X.Y.Z.yaml in $KEVIN_PLUGIN_INDEX_DIR.\n" +
		"Requires minisign on PATH and KEVIN_PLUGIN_INDEX_DIR set to a\n" +
		"local clone of the index repo with plugins/echo/plugin.yaml\n" +
		"already in it. Pushing either repo to its remote stays manual.",
	Body: func(ctx context.Context, mf *GnobMakefile) error {
		args := mf.TargetArgs()
		if len(args) != 1 || !echoPluginIndexVersionPattern.MatchString(args[0]) {
			return fmt.Errorf("publish-echo-plugin: usage: ./build/gnob publish-echo-plugin X.Y.Z")
		}
		version := args[0]

		indexDir := os.Getenv("KEVIN_PLUGIN_INDEX_DIR")
		if indexDir == "" {
			return fmt.Errorf("publish-echo-plugin: KEVIN_PLUGIN_INDEX_DIR is not set")
		}
		echoDir := filepath.Join(indexDir, "plugins", "echo")
		if _, err := os.Stat(filepath.Join(echoDir, "plugin.yaml")); err != nil {
			return fmt.Errorf("publish-echo-plugin: %w", err)
		}
		versionFile := filepath.Join(echoDir, "versions", version+".yaml")
		if _, err := os.Stat(versionFile); err == nil {
			return fmt.Errorf("publish-echo-plugin: %s already exists, versions are never overwritten", versionFile)
		}

		if err := mf.Depend(ctx, "build"); err != nil {
			return err
		}

		tarPaths := make([]string, 0, len(echoPluginPlatforms))
		for _, p := range echoPluginPlatforms {
			tarPath, err := packEchoPlugin(ctx, version, p[0], p[1])
			if err != nil {
				return err
			}
			tarPaths = append(tarPaths, tarPath)
		}

		if err := run(ctx, cmd.WithStdin(os.Stdin), "minisign", append([]string{"-Sm"}, tarPaths...)...); err != nil {
			return fmt.Errorf("publish-echo-plugin: sign %s: %w", strings.Join(tarPaths, " "), err)
		}

		ociRef := EchoPluginOCIRepo + ":" + version
		sources := make([]string, 0, len(echoPluginPlatforms))
		for i, p := range echoPluginPlatforms {
			source := ociRef + "-" + p[0] + "-" + p[1]
			if err := run(ctx, nil, "bin/kevin", "plugin", "push", tarPaths[i], source); err != nil {
				return err
			}
			sources = append(sources, source)
		}
		if err := run(ctx, nil, "bin/kevin", append([]string{"plugin", "manifest", "create", ociRef}, sources...)...); err != nil {
			return err
		}

		body := "version: " + version + "\nsource:\n  oci: " + ociRef + "\n  signing:\n    scheme: minisign\n"
		if err := os.WriteFile(versionFile, []byte(body), 0o644); err != nil {
			return fmt.Errorf("publish-echo-plugin: write %s: %w", versionFile, err)
		}

		relVersionFile := filepath.Join("plugins", "echo", "versions", version+".yaml")
		if err := run(ctx, cmd.WithDir(indexDir), "git", "add", relVersionFile); err != nil {
			return fmt.Errorf("publish-echo-plugin: stage %s: %w", relVersionFile, err)
		}
		if err := run(ctx, cmd.WithDir(indexDir), "git", "commit", "-m", "Release echo "+version); err != nil {
			return fmt.Errorf("publish-echo-plugin: commit %s: %w", relVersionFile, err)
		}

		logger.Info("[kevin:publish-echo-plugin] published, push both repos to their remotes when ready",
			"oci", ociRef, "index", indexDir)
		return nil
	},
}

// packEchoPlugin cross-compiles kevin-plugin-echo for goos/goarch into its
// own staging directory under bin/echo, packs it as an echo package for
// that platform, and returns the package's path. Any signature left beside
// a package of the same name by an earlier run is removed, since push would
// publish it.
func packEchoPlugin(ctx context.Context, version, goos, goarch string) (string, error) {
	stageDir := filepath.Join("bin", "echo", goos+"_"+goarch)
	if err := os.RemoveAll(stageDir); err != nil {
		return "", fmt.Errorf("publish-echo-plugin: clear %s: %w", stageDir, err)
	}
	if err := os.MkdirAll(stageDir, 0o750); err != nil {
		return "", fmt.Errorf("publish-echo-plugin: create %s: %w", stageDir, err)
	}
	if err := crossCompile(ctx, goos, goarch, filepath.Join(stageDir, "kevin-plugin-echo"), "./cmd/kevin-plugin-echo",
		"-trimpath", "-ldflags", "-X main.version=v"+version); err != nil {
		return "", err
	}

	tarPath := filepath.Join("bin", "kevin-plugin-echo-"+version+"-"+goos+"_"+goarch+".tar.gz")
	for _, sibling := range []string{tarPath + ".minisig", tarPath + ".sigstore.json"} {
		if err := os.Remove(sibling); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("publish-echo-plugin: remove %s: %w", sibling, err)
		}
	}
	if err := run(ctx, nil, "bin/kevin", "plugin", "pack", stageDir,
		"-o", tarPath,
		"--name", "echo",
		"--version", version,
		"--description", "Example Plugin 'echo'",
		"--entrypoint", "kevin-plugin-echo",
		"--platform", goos+"/"+goarch,
	); err != nil {
		return "", err
	}
	return tarPath, nil
}

// crossCompile builds the Go package pkg for goos/goarch, with cgo off, into
// out. flags go to go build before the package.
func crossCompile(ctx context.Context, goos, goarch, out, pkg string, flags ...string) error {
	env := cmd.WithEnvVars(map[string]string{
		"GOOS":        goos,
		"GOARCH":      goarch,
		"CGO_ENABLED": "0",
	})
	args := append(append([]string{"build", "-o", out}, flags...), pkg)
	return run(ctx, env, "go", args...)
}

// stageFile copies src to dst, creating dst's parent directory as needed and
// giving dst mode 0o755.
func stageFile(src, dst string) (err error) {
	if mkdirErr := os.MkdirAll(filepath.Dir(dst), 0o750); mkdirErr != nil {
		return fmt.Errorf("package-plugin: create %q: %w", filepath.Dir(dst), mkdirErr)
	}

	in, err := os.Open(src) //nolint:gosec // src is a build-script-controlled path, not user input
	if err != nil {
		return fmt.Errorf("package-plugin: open %q: %w", src, err)
	}
	defer in.Close() //nolint:errcheck // read-only handle, nothing to flush

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755) //nolint:gosec // dst is a build-script-controlled path, not user input; 0o755 gives the staged entrypoint its exec bit
	if err != nil {
		return fmt.Errorf("package-plugin: create %q: %w", dst, err)
	}
	defer func() {
		if closeErr := out.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("package-plugin: close %q: %w", dst, closeErr)
		}
	}()

	if _, err = io.Copy(out, in); err != nil {
		return fmt.Errorf("package-plugin: copy %q: %w", dst, err)
	}
	return nil
}

// RelayImageTag is the image that RelayImage builds.
const RelayImageTag = "kevin-relay:dev"

var RelayImage = GnobMakeTarget{
	Name: "relay-image",
	Desc: "build the kevin-relay docker image",
	LongDesc: "Cross-compiles kevin-relay for linux and the host architecture, then\n" +
		"builds " + RelayImageTag + " from build/relay.Dockerfile. If podman is\n" +
		"also installed, loads the image into podman's store too.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		dir, err := os.MkdirTemp("", "kevin-relay-image-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir) //nolint:errcheck // best effort cleanup of a temp directory

		bin := filepath.Join(dir, "linux", runtime.GOARCH, "kevin-relay")
		if err = os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			return err
		}
		if err = crossCompile(ctx, "linux", runtime.GOARCH, bin, "./cmd/kevin-relay"); err != nil {
			return err
		}

		if err = run(ctx, nil, "docker", "build",
			"-f", "build/relay.Dockerfile",
			"--build-arg", "TARGETARCH="+runtime.GOARCH,
			"-t", RelayImageTag, dir); err != nil {
			return err
		}

		if _, err = exec.LookPath("podman"); err != nil {
			return nil
		}
		return loadRelayImageIntoPodman(ctx)
	},
}

// loadRelayImageIntoPodman pipes RelayImageTag from "docker save" into
// "podman load".
func loadRelayImageIntoPodman(ctx context.Context) error {
	return cmd.Exec(ctx, "docker", "save", RelayImageTag).
		PipeOpt(cmd.ExecOptions(cmd.WithStdout(os.Stdout), cmd.WithStderr(os.Stderr)), "podman", "load").
		Run()
}

// releaseVersionPattern matches a Go-module-compatible semver tag.
var releaseVersionPattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-.+)?$`)

// versionFile is embedded by internal/version, and read by both
// internal/cmd (kevin --version) and internal/relay (the default relay
// image tag), so it reads correctly from a module proxy or GitHub source
// archive too, not just a goreleaser build.
const versionFile = "internal/version/VERSION"

// docsVersionFile is a Hugo data file the docs site reads (via the
// {{% version %}} shortcode) to avoid hardcoding the version in prose.
const docsVersionFile = "docs/site/data/version.yaml"

const (
	// changie's directory, and the changelog it generates.
	changesDir    = ".changes"
	changelogFile = "CHANGELOG.md"
)

// releaseVersionArg returns the one version argument of target, such as v1.2.3.
func releaseVersionArg(mf *GnobMakefile, target string) (string, error) {
	args := mf.TargetArgs()
	if len(args) != 1 || !releaseVersionPattern.MatchString(args[0]) {
		return "", fmt.Errorf("%s: usage: ./build/gnob %s vX.Y.Z", target, target)
	}
	return args[0], nil
}

// requireCleanTree fails when the working tree has uncommitted changes.
func requireCleanTree(ctx context.Context, target string) error {
	var status strings.Builder
	if err := cmd.ExecOpt(ctx, cmd.WithStdout(&status), "git", "status", "--porcelain").Run(); err != nil {
		return fmt.Errorf("%s: git status: %w", target, err)
	}
	if strings.TrimSpace(status.String()) != "" {
		return fmt.Errorf("%s: working tree is dirty, commit or stash first", target)
	}
	return nil
}

var ReleasePrepare = GnobMakeTarget{
	Name: "release-prepare",
	Desc: "batch the changelog and commit the version files for a release",
	LongDesc: "Usage: `./build/gnob release-prepare v1.2.3`. Batches\n" +
		".changes/unreleased into .changes/v1.2.3.md, regenerates CHANGELOG.md,\n" +
		"writes internal/version/VERSION and docs/site/data/version.yaml, and\n" +
		"commits them as \"Release v1.2.3\". It makes no tag and pushes nothing:\n" +
		"run it on a branch, open a pull request, and tag the merged commit.\n" +
		"Fails if .changes/unreleased has no changie entries.",
	Body: func(ctx context.Context, mf *GnobMakefile) error {
		version, err := releaseVersionArg(mf, "release-prepare")
		if err != nil {
			return err
		}
		if err = requireCleanTree(ctx, "release-prepare"); err != nil {
			return err
		}

		if cmd.ExecOpt(ctx, nil, "git", "rev-parse", "--verify", "--quiet", "refs/tags/"+version).Run() == nil {
			return fmt.Errorf("release-prepare: tag %s already exists", version)
		}

		if err = tool(ctx, "changie", "batch", version, "--allow-no-changes=false", "--dry-run"); err != nil {
			return fmt.Errorf("release-prepare: no changie entries to release: %w", err)
		}

		if err = tool(ctx, "changie", "batch", version); err != nil {
			return fmt.Errorf("release-prepare: batch changie entries: %w", err)
		}
		if err = tool(ctx, "changie", "merge"); err != nil {
			return fmt.Errorf("release-prepare: merge %s: %w", changelogFile, err)
		}

		if err = os.WriteFile(versionFile, []byte(version+"\n"), 0o644); err != nil {
			return fmt.Errorf("release-prepare: write %s: %w", versionFile, err)
		}
		docsVersion := fmt.Sprintf("version: %q\n", strings.TrimPrefix(version, "v"))
		if err = os.WriteFile(docsVersionFile, []byte(docsVersion), 0o644); err != nil {
			return fmt.Errorf("release-prepare: write %s: %w", docsVersionFile, err)
		}
		if err = run(ctx, nil, "git", "add", changesDir, versionFile, docsVersionFile, changelogFile); err != nil {
			return fmt.Errorf("release-prepare: stage release files: %w", err)
		}
		if err = run(ctx, nil, "git", "commit", "-m", "Release "+version); err != nil {
			return fmt.Errorf("release-prepare: commit %s: %w", versionFile, err)
		}
		return nil
	},
}

var ReleasePublish = GnobMakeTarget{
	Name: "release-publish",
	Desc: "publish the release that HEAD is tagged for with GoReleaser",
	LongDesc: "Usage: `./build/gnob release-publish [dry-run]`. HEAD must carry\n" +
		"exactly one vX.Y.Z tag, made by hand after release-prepare's commit was\n" +
		"merged, and the tree must be clean. Builds everything once with no network\n" +
		"writes, then publishes: cross-built kevin, the multi-arch kevin-relay image\n" +
		"on ghcr.io, and the GitHub release. With `dry-run` it stops after the\n" +
		"build. Publishing needs GITHUB_TOKEN (repo + write:packages scope), `docker\n" +
		"login ghcr.io` and a docker-container buildx builder already in place, and\n" +
		"the release commit already on GitHub: GoReleaser creates the tag there\n" +
		"against that commit, so it must exist first. gnob does none of this for you.",
	Body: func(ctx context.Context, mf *GnobMakefile) error {
		args := mf.TargetArgs()
		dryRun := len(args) == 1 && args[0] == "dry-run"
		if len(args) > 1 || (len(args) == 1 && !dryRun) {
			return fmt.Errorf("release-publish: usage: ./build/gnob release-publish [dry-run]")
		}

		version, err := releaseTagAtHead(ctx)
		if err != nil {
			return err
		}
		if err = requireCleanTree(ctx, "release-publish"); err != nil {
			return err
		}
		recorded, err := os.ReadFile(versionFile)
		if err != nil {
			return fmt.Errorf("release-publish: read %s: %w", versionFile, err)
		}
		if strings.TrimSpace(string(recorded)) != version {
			return fmt.Errorf("release-publish: %s says %q but HEAD is tagged %s", versionFile, strings.TrimSpace(string(recorded)), version)
		}
		releaseNotes := filepath.Join(changesDir, version+".md")
		if _, err = os.Stat(releaseNotes); err != nil {
			return fmt.Errorf("release-publish: release notes: %w", err)
		}

		if err = tool(ctx, "goreleaser", "release", "--clean", "--skip=publish", "--release-notes", releaseNotes); err != nil {
			return fmt.Errorf("release-publish: build failed, nothing published: %w", err)
		}
		if dryRun {
			return nil
		}

		if os.Getenv("GITHUB_TOKEN") == "" {
			return fmt.Errorf("release-publish: GITHUB_TOKEN is not set")
		}
		return tool(ctx, "goreleaser", "release", "--clean", "--release-notes", releaseNotes)
	},
}

// releaseTagAtHead returns the one release tag that points at HEAD.
func releaseTagAtHead(ctx context.Context) (string, error) {
	var out strings.Builder
	if err := cmd.ExecOpt(ctx, cmd.WithStdout(&out), "git", "tag", "--points-at", "HEAD", "--list", "v*").Run(); err != nil {
		return "", fmt.Errorf("release-publish: list the tags at HEAD: %w", err)
	}
	var versions []string
	for _, tag := range strings.Fields(out.String()) {
		if releaseVersionPattern.MatchString(tag) {
			versions = append(versions, tag)
		}
	}
	if len(versions) != 1 {
		return "", fmt.Errorf("release-publish: HEAD needs exactly one vX.Y.Z tag, found %d", len(versions))
	}
	return versions[0], nil
}

const (
	// DocsDir is where the Hugo project and its markdown content live.
	DocsDir = "docs/site"

	// PagesDir is the persistent gh-pages worktree that Docs writes into.
	// Set up once with: git worktree add --orphan -b gh-pages gh-pages
	PagesDir = "gh-pages"
)

// buildHugoSite runs hugo against DocsDir, writing into PagesDir.
func buildHugoSite(ctx context.Context) error {
	return run(ctx, cmd.WithDir(DocsDir), "hugo",
		"--destination", "../../"+PagesDir, "--minify")
}

var DocsServe = GnobMakeTarget{
	Name: "docs-serve",
	Desc: "run the Hugo dev server for the documentation site",
	LongDesc: "Serves docs/site/ with live reload at http://localhost:1313/.\n" +
		"Requires the hugo binary on PATH, same as the docs target. Interrupt\n" +
		"to stop.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		logger.Info("[kevin:docs-serve] starting the Hugo dev server, interrupt to stop")
		return run(ctx, cmd.WithDir(DocsDir), "hugo", "server")
	},
}

var Docs = GnobMakeTarget{
	Name: "docs",
	Desc: "build the documentation site",
	LongDesc: "Builds the Hugo site under docs/site/ into the gh-pages/ worktree.\n" +
		"Requires the hugo binary on PATH - kevin does not pin a Hugo version,\n" +
		"the same way it does not pin docker - and requires the gh-pages/\n" +
		"worktree to already exist (git worktree add --orphan -b gh-pages gh-pages,\n" +
		"or run the gh-pages target instead, which sets that up). Docs only\n" +
		"writes files; committing and pushing gh-pages is a separate, manual\n" +
		"step - use the gh-pages target for that instead.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		if _, err := os.Stat(PagesDir); err != nil {
			return fmt.Errorf("docs: %s does not exist, set it up first with "+
				"`git worktree add --orphan -b gh-pages gh-pages`: %w", PagesDir, err)
		}
		return buildHugoSite(ctx)
	},
}

var DocsCheck = GnobMakeTarget{
	Name: "docs-check",
	Desc: "build the documentation site and check its internal links",
	LongDesc: "Builds docs/site/ into a temporary directory and runs cmd/docs-check,\n" +
		"which fails on any internal link to a missing page or #anchor.\n" +
		"Requires hugo on PATH.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		dir, err := os.MkdirTemp("", "kevin-docs-check-")
		if err != nil {
			return fmt.Errorf("docs-check: create a temporary directory: %w", err)
		}
		defer os.RemoveAll(dir)
		if err = run(ctx, cmd.WithDir(DocsDir), "hugo", "--quiet", "--baseURL", "/", "--destination", dir); err != nil {
			return fmt.Errorf("docs-check: build the site: %w", err)
		}
		return goRun(ctx, "run", "./cmd/docs-check", dir)
	},
}

var GHPages = GnobMakeTarget{
	Name: "gh-pages",
	Desc: "rebuild gh-pages from scratch and commit it",
	LongDesc: "Wipes the gh-pages/ worktree and the gh-pages branch, recreates\n" +
		"both as a fresh orphan branch, builds the Hugo site into it, and\n" +
		"commits the result as that branch's only commit. gh-pages history\n" +
		"holds no information worth keeping - it's build output - so each run\n" +
		"replaces it outright rather than accumulating commits. Still does not\n" +
		"push: `git push --force origin gh-pages` is a separate, manual step.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		if err := os.RemoveAll(PagesDir); err != nil {
			return fmt.Errorf("gh-pages: remove %s: %w", PagesDir, err)
		}

		if err := run(ctx, nil, "git", "worktree", "prune"); err != nil {
			return fmt.Errorf("gh-pages: prune stale worktree metadata: %w", err)
		}

		if cmd.ExecOpt(ctx, nil, "git", "show-ref", "--verify", "--quiet", "refs/heads/gh-pages").Run() == nil {
			if err := run(ctx, nil, "git", "branch", "-D", "gh-pages"); err != nil {
				return fmt.Errorf("gh-pages: delete the existing branch: %w", err)
			}
		}
		if err := run(ctx, nil, "git", "worktree", "add", "--orphan", "-b", "gh-pages", PagesDir); err != nil {
			return fmt.Errorf("gh-pages: create the worktree: %w", err)
		}
		if err := buildHugoSite(ctx); err != nil {
			return err
		}
		if err := run(ctx, cmd.WithDir(PagesDir), "git", "add", "-A"); err != nil {
			return fmt.Errorf("gh-pages: stage the build output: %w", err)
		}
		if err := run(ctx, cmd.WithDir(PagesDir), "git", "commit", "-m", "Rebuild the documentation site"); err != nil {
			return fmt.Errorf("gh-pages: commit the build output: %w", err)
		}
		logger.Info("[kevin:gh-pages] rebuilt and committed; push when ready: git push --force origin gh-pages")
		return nil
	},
}

// coverageRawDir returns the absolute path of the raw GOCOVERDIR for a test
// tier ("unit", "integration", "e2e"), creating it if needed. Absolute
// because the e2e target's kevin subprocess runs with a different cwd.
func coverageRawDir(tier string) (string, error) {
	dir, err := filepath.Abs(filepath.Join("coverage", "raw", tier))
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

var Test = GnobMakeTarget{
	Name:     "test",
	Desc:     "run the tests",
	LongDesc: "Runs the full test suite with the race detector.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		dir, err := coverageRawDir("unit")
		if err != nil {
			return err
		}
		return goRun(ctx, "test", "-race", "-cover", "-covermode=atomic", "./...", "-args", "-test.gocoverdir="+dir)
	},
}

var Integration = GnobMakeTarget{
	Name: "integration",
	Desc: "run the integration test suites",
	LongDesc: "Runs the tests behind the integration build tag. These suites need\n" +
		"a running Docker daemon and take several minutes.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		dir, err := coverageRawDir("integration")
		if err != nil {
			return err
		}
		// One package at a time: each one starts clusters and builds with -race, and
		// running them together overloads a small host until etcd and kubeadm time out.
		return goRun(ctx, "test", "-tags", "integration", "-race", "-cover", "-covermode=atomic",
			"-p", "1", "-timeout", "5400s", "./...", "-args", "-test.gocoverdir="+dir)
	},
}

var Lint = GnobMakeTarget{
	Name:     "lint",
	Desc:     "run golangci-lint",
	LongDesc: "Runs golangci-lint with the repository configuration.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		if err := tool(ctx, "golangci-lint", "run", "./..."); err != nil {
			return err
		}
		// tests/e2e is its own module, so ./... above never reaches it.
		return goRun(ctx, "-C", "tests/e2e", "tool", "-modfile=../../tools.mod",
			"golangci-lint", "run", "--config", "../../.golangci.yaml", "./...")
	},
}

var Fmt = GnobMakeTarget{
	Name:     "fmt",
	Desc:     "format the code",
	LongDesc: "Applies gofumpt and orders imports with gci.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		if err := tool(ctx, "gci", "write",
			"-s", "standard", "-s", "default", "-s", "prefix(github.com/kevin-env/kevin)",
			"--skip-generated", "./"); err != nil {
			return err
		}
		return tool(ctx, "gofumpt", "-l", "-w", ".")
	},
}

var Tidy = GnobMakeTarget{
	Name: "tidy",
	Desc: "tidy the module",
	LongDesc: "Runs go mod tidy in the root module and in tests/e2e. tools.mod is\n" +
		"not tidied: it holds only tool directives, and is maintained with\n" +
		"`go get -modfile=tools.mod -tool <pkg>`.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		if err := goRun(ctx, "mod", "tidy"); err != nil {
			return err
		}
		return goRun(ctx, "-C", "tests/e2e", "mod", "tidy")
	},
}

var Clean = GnobMakeTarget{
	Name:     "clean",
	Desc:     "remove build output",
	LongDesc: "Removes bin/ and the environment state of the examples.",
	Body: func(_ context.Context, _ *GnobMakefile) error {
		for _, path := range []string{"bin", "examples/echo/.kevin", "examples/web/.kevin"} {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
		}
		return nil
	},
}

var E2E = GnobMakeTarget{
	Name: "e2e",
	Desc: "run the end-to-end test suite",
	LongDesc: "Runs the tests behind the e2e build tag, driving the real kevin\n" +
		"binary. Needs a running Docker daemon and takes several minutes.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		dir, err := coverageRawDir("e2e")
		if err != nil {
			return err
		}
		return run(ctx, cmd.WithEnvVars(map[string]string{"GOCOVERDIR": dir}),
			"go", "-C", "tests/e2e", "test", "-tags", "e2e", "-race", "-v", "-timeout", "2700s", "./...")
	},
}

var Coverage = GnobMakeTarget{
	Name: "coverage",
	Desc: "merge coverage from test/integration/e2e into one report",
	LongDesc: "Merges whatever raw coverage data exists under coverage/raw from\n" +
		"prior test/integration/e2e runs into coverage/merged, then writes\n" +
		"coverage/coverage.out and coverage/coverage.html, leaving out files\n" +
		"with a \"Code generated\" header.",
	Body: func(ctx context.Context, _ *GnobMakefile) error {
		var inputs []string
		for _, tier := range []string{"unit", "integration", "e2e"} {
			dir := filepath.Join("coverage", "raw", tier)
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) == 0 {
				continue
			}
			inputs = append(inputs, dir)
		}
		if len(inputs) == 0 {
			return fmt.Errorf("coverage: no raw coverage data under coverage/raw - run test/integration/e2e first")
		}

		merged := filepath.Join("coverage", "merged")
		if err := os.RemoveAll(merged); err != nil {
			return err
		}
		if err := os.MkdirAll(merged, 0o755); err != nil {
			return err
		}
		if err := goRun(ctx, "tool", "covdata", "merge", "-i="+strings.Join(inputs, ","), "-o="+merged); err != nil {
			return err
		}
		if err := goRun(ctx, "tool", "covdata", "percent", "-i="+merged); err != nil {
			return err
		}

		full := filepath.Join("coverage", "full.out")
		if err := goRun(ctx, "tool", "covdata", "textfmt", "-i="+merged, "-o="+full); err != nil {
			return err
		}
		profile := filepath.Join("coverage", "coverage.out")
		if err := dropGeneratedCoverage(full, profile); err != nil {
			return err
		}
		return goRun(ctx, "tool", "cover", "-html="+profile, "-o="+filepath.Join("coverage", "coverage.html"))
	},
}

// dropGeneratedCoverage copies the coverage profile in to out without the
// lines for files that carry the standard "Code generated ... DO NOT EDIT."
// header.
func dropGeneratedCoverage(in, out string) error {
	data, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	generated := make(map[string]bool)
	var kept []string
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		file, _, _ := strings.Cut(line, ":")
		isGen, seen := generated[file]
		if !seen {
			isGen = hasGeneratedHeader(strings.TrimPrefix(file, modulePath+"/"))
			generated[file] = isGen
		}
		if !isGen {
			kept = append(kept, line)
		}
	}
	return os.WriteFile(out, []byte(strings.Join(kept, "\n")+"\n"), 0o644) //nolint:gosec // a coverage report is not secret
}

// modulePath is the Go module path that prefixes every file in a coverage
// profile.
const modulePath = "github.com/kevin-env/kevin"

var generatedHeader = regexp.MustCompile(`^// Code generated .* DO NOT EDIT\.$`)

// hasGeneratedHeader reports whether the Go file at path carries a
// generated-code header before its package clause. A file that cannot be
// read, such as the "mode:" line of a profile, is not generated.
func hasGeneratedHeader(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close() //nolint:errcheck // read-only handle

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if generatedHeader.MatchString(line) {
			return true
		}
		if strings.HasPrefix(line, "package ") {
			return false
		}
	}
	return false
}
