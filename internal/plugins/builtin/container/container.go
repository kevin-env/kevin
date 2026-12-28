// Package container implements the builtin:container step.
//
// A container is a resource step that manages a container lifecycle.
package container

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kevin-env/kevin/internal/container"
	"github.com/kevin-env/kevin/internal/container/engines"
	"github.com/kevin-env/kevin/plugin"
)

//go:embed schema.cue
var schema []byte

// caPath is where the plugin mounts the kevin CA inside a container.
const caPath = "/usr/local/share/ca-certificates/kevin.crt"

// pollInterval is the wait between two checks of the container state.
const pollInterval = 100 * time.Millisecond

// config is the decoded with block of one step.
type config struct {
	Image        string            `json:"image"`
	Build        *buildConfig      `json:"build"`
	Pull         bool              `json:"pull"`
	User         string            `json:"user"`
	Workdir      string            `json:"workdir"`
	CPUs         string            `json:"cpus"`
	Memory       string            `json:"memory"`
	Cmd          []string          `json:"cmd"`
	Entrypoint   []string          `json:"entrypoint"`
	Env          map[string]string `json:"env"`
	Ports        []string          `json:"ports"`
	Volumes      []string          `json:"volumes"`
	Proxy        bool              `json:"proxy"`
	Egress       []string          `json:"egress"`
	StartTimeout string            `json:"start_timeout"`
	Expose       map[string]expose `json:"expose"`
}

// buildConfig is the with block's build entry: the local Dockerfile to build
// the step's image from.
type buildConfig struct {
	Context    string            `json:"context"`
	Dockerfile string            `json:"dockerfile"`
	Args       map[string]string `json:"args"`
	Target     string            `json:"target"`
}

// expose is one entry of the with block's expose map: a container port
// reachable from the host, either published directly as raw TCP or UDP, or
// routed through the environment's relay. The map key is its name.
type expose struct {
	Port     int             `json:"port"`
	Protocol plugin.Protocol `json:"protocol"`
	HostPort int             `json:"host_port"`
	Relay    bool            `json:"relay"`
}

// Container is the container step.
type Container struct{}

// New returns a container step.
func New() plugin.Step { return plugin.Typed(schema, Container{}) } //nolint:ireturn // the step is the SDK contract

// Container must keep satisfying plugin.TypedStep.
var _ plugin.TypedStep[config] = Container{}

// Kind reports that a container step creates and destroys a resource.
func (Container) Kind() plugin.StepKind { return plugin.StepKindResource }

// Container must keep satisfying plugin.IdempotentStep.
var _ plugin.IdempotentStep = Container{}

// Idempotent reports that a container step is idempotent. Up and Ensure reuse
// a container that matches and replace any other one under the name.
func (Container) Idempotent() bool { return true }

// Container must keep satisfying plugin.TypedPreparer.
var _ plugin.TypedPreparer[config] = Container{}

// Prepare reports the hosts that the with block's egress lets the container
// reach, and the ownership key of the step's container.
func (Container) Prepare(_ context.Context, cfg config, req *plugin.UpRequest) (*plugin.PrepareResult, error) {
	name := containerName(req.Env.Project, req.Env.Scope, req.Step)
	// The step reports no ownership entry, but declaring the key lets the
	// engine catch two steps that name one container.
	return &plugin.PrepareResult{EgressAllow: cfg.Egress, OwnershipKeys: []string{ownershipKey(name)}}, nil
}

// ownershipKey is the key of the ownership entry for the container called name.
func ownershipKey(name string) string { return "container/" + name }

// Up brings the container up. A container under the name that matches the
// declared settings and image is reused, and started if it stopped. Any other
// container under the name, whoever made it, is removed and created afresh.
func (Container) Up(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	return bringUp(ctx, cfg, req, out)
}

// Container must keep satisfying plugin.TypedEnsurer.
var _ plugin.TypedEnsurer[config] = Container{}

// Ensure brings the container up exactly as Up does, in either scope. The
// scopes differ in how long the container lives, not in what is done to one
// that exists.
func (Container) Ensure(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	return bringUp(ctx, cfg, req, out)
}

// bringUp is Up and Ensure.
func bringUp(ctx context.Context, cfg config, req *plugin.UpRequest, out plugin.Emitter) (*plugin.Result, error) {
	timeout, err := time.ParseDuration(cfg.StartTimeout)
	if err != nil {
		return nil, fmt.Errorf("container: start_timeout %q: %w", cfg.StartTimeout, err)
	}

	runtime := newRuntime(req.Env)
	name := containerName(req.Env.Project, req.Env.Scope, req.Step)

	info, err := runtime.Inspect(ctx, name)
	if errors.Is(err, container.ErrNotFound) {
		return create(ctx, runtime, cfg, req, name, timeout, out)
	}
	if err != nil {
		return nil, err
	}

	if why := mismatch(ctx, runtime, cfg, req, info); why != "" {
		out.Log("stdout", fmt.Sprintf("replacing %s: %s", name, why))
		if err = runtime.Remove(ctx, name); err != nil {
			return nil, err
		}
		return create(ctx, runtime, cfg, req, name, timeout, out)
	}

	if !info.Running {
		out.Log("stdout", "starting "+name)
		if err = runtime.Start(ctx, info.ID); err != nil {
			return nil, err
		}
	} else {
		out.Log("stdout", "reusing "+name)
	}
	return finish(ctx, runtime, cfg, req, info.ID, name, time.Now().Add(timeout), out)
}

// mismatch says why the existing container is not the one the step declares,
// or returns an empty string when it is. A container matches when it carries
// the hash of the declared settings and was created from the image that the
// reference names now, so a tag that moved or an image that was rebuilt
// replaces it. A container that kevin did not create has no hash, and an image
// that the engine cannot show cannot be shown to match.
func mismatch(ctx context.Context, runtime engineRuntime, cfg config, req *plugin.UpRequest, info container.Container) string {
	have := info.Labels[container.LabelSpec]
	if have == "" {
		return "kevin did not create it"
	}
	if have != fingerprint(cfg, req) {
		return "its settings changed"
	}
	want, err := runtime.ImageID(ctx, imageRef(cfg, req))
	if err != nil {
		return "its image is not available"
	}
	if want != info.ImageID {
		return "its image changed"
	}
	return ""
}

// imageRef is the image that the step runs: the one it names, or the tag that
// its build produces.
func imageRef(cfg config, req *plugin.UpRequest) string {
	if cfg.Build != nil {
		return imageTag(req.Env.Project, req.Env.Scope, req.Step)
	}
	return cfg.Image
}

// create builds the image if the step has a build entry, runs a new
// container, and waits for it.
func create(ctx context.Context, runtime engineRuntime, cfg config, req *plugin.UpRequest, name string, timeout time.Duration, out plugin.Emitter) (*plugin.Result, error) {
	labels := map[string]string{
		container.LabelProject: req.Env.Project,
		container.LabelScope:   container.ScopeLabel(req.Env.Project, req.Env.Scope.String()),
		container.LabelURN:     container.URNLabel(req.Env.Project, req.Env.Scope.String(), req.Step),
		container.LabelSpec:    fingerprint(cfg, req),
	}

	image := imageRef(cfg, req)
	if cfg.Build != nil {
		out.Progress("building", 0, 0)
		err := runtime.Build(ctx, buildSpec(cfg.Build, image, req.Env.ProjectDir, labels), plugin.NewLineWriter(out, "build"))
		if err != nil {
			return nil, err
		}
		out.Progress("starting", 0, 0)
	}

	spec := runSpec(cfg, req, name, image, labels)
	out.Log("stdout", "starting "+image)
	id, err := runtime.Run(ctx, spec)
	if err != nil {
		return nil, err
	}

	// The deadline starts once the engine has created the container. Run
	// pulls a missing image first, and a slow pull must not use up the time
	// that start_timeout gives the container to start.
	return finish(ctx, runtime, cfg, req, id, name, time.Now().Add(timeout), out)
}

// runSpec builds the container the with block declares.
func runSpec(cfg config, req *plugin.UpRequest, name, image string, labels map[string]string) container.RunSpec {
	spec := container.RunSpec{
		Image:      image,
		Name:       name,
		Network:    req.Env.Network,
		Alias:      req.Step,
		Pull:       cfg.Pull,
		User:       cfg.User,
		Workdir:    cfg.Workdir,
		CPUs:       cfg.CPUs,
		Memory:     cfg.Memory,
		Cmd:        cfg.Cmd,
		Entrypoint: cfg.Entrypoint,
		Ports:      buildPorts(cfg),
		Volumes:    cfg.Volumes,
		Labels:     labels,
		Env:        buildEnv(cfg, req),
	}
	if cfg.Proxy && req.Env.CAPath != "" {
		spec.Volumes = append(spec.Volumes, req.Env.CAPath+":"+caPath+":ro")
	}
	if req.Env.Relay != "" {
		spec.DNS = []string{req.Env.Relay}
	}
	return spec
}

// fingerprint hashes the settings that make a container the one the step
// declares. It leaves out the network and DNS address, which belong to the
// session, and it names the image by reference. The ID of the image is
// compared apart from it, in [mismatch].
func fingerprint(cfg config, req *plugin.UpRequest) string {
	spec := runSpec(cfg, req, "", imageRef(cfg, req), nil)
	spec.Network, spec.DNS = "", nil
	var build buildConfig
	if cfg.Build != nil {
		build = *cfg.Build
	}
	// %#v prints map entries in key order, so the text is stable.
	raw := fmt.Sprintf("%#v|%#v|%t", spec, build, cfg.Build != nil)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// finish waits for the container to run and reports it.
func finish(ctx context.Context, runtime engineRuntime, cfg config, req *plugin.UpRequest, id, name string, deadline time.Time, out plugin.Emitter) (*plugin.Result, error) {
	info, err := waitRunning(ctx, runtime, name, deadline, out)
	if err != nil {
		return nil, err
	}

	out.Log("stdout", "running as "+name)

	exposed, err := exposedPorts(cfg, info, req.Step, req.Env.RelaySOCKS5Addr, req.Env.RelaySOCKS5UDPAddrs)
	if err != nil {
		return nil, err
	}

	return &plugin.Result{
		Outputs:      plugin.StringMap(outputs(id, name, info, req.Env.Network)),
		ExposedPorts: exposed,
		Details:      stepDetails(exposed),
		Containers:   containerInfo(id, name, info),
	}, nil
}

// imageTag names the image that a build step produces. Image names must be
// lowercase.
func imageTag(project string, scope plugin.Scope, step string) string {
	return strings.ToLower("kevin-" + project + "-" + scope.String() + "-" + step + ":latest")
}

// buildSpec turns a build entry into a [container.BuildSpec]. The context resolves
// against projectDir when it is relative, and the Dockerfile against the
// context, unless it is absolute.
func buildSpec(b *buildConfig, tag, projectDir string, labels map[string]string) container.BuildSpec {
	dir := b.Context
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(projectDir, dir)
	}
	dockerfile := b.Dockerfile
	if !filepath.IsAbs(dockerfile) {
		dockerfile = filepath.Join(dir, dockerfile)
	}
	return container.BuildSpec{
		Context:    dir,
		Dockerfile: dockerfile,
		Tag:        tag,
		Args:       b.Args,
		Target:     b.Target,
		Labels:     labels,
	}
}

// containerInfo reports the one container a builtin:container step
// manages, for the relay's transparent capture and for any dependent
// step's UpRequest.Containers - empty when the container has no network
// namespace of its own (info.NetnsPath is only set once it's running).
func containerInfo(id, name string, info container.Container) []plugin.ContainerInfo {
	return []plugin.ContainerInfo{{ID: id, Name: name, NetnsPath: info.NetnsPath}}
}

// buildPorts is the full list of ports to publish: the step's own ports:
// list, plus one entry per expose declaration that isn't relay-routed.
// Iterates cfg.Expose in name order, so a rebuilt --publish list stays
// stable run to run despite Go's randomized map iteration.
func buildPorts(cfg config) []string {
	ports := slices.Clone(cfg.Ports)
	for _, name := range slices.Sorted(maps.Keys(cfg.Expose)) {
		e := cfg.Expose[name]
		if e.Relay {
			continue
		}
		ports = append(ports, publishSpec(e))
	}
	return ports
}

// publishSpec builds a docker --publish string for one expose entry, on the
// loopback like every other published port here - the host process that
// reaches it is on the host, not the docker network.
func publishSpec(e expose) string {
	host := ""
	if e.HostPort > 0 {
		host = strconv.Itoa(e.HostPort)
	}
	spec := "127.0.0.1:" + host + ":" + strconv.Itoa(e.Port)
	if e.Protocol == plugin.ProtocolUDP {
		spec += "/udp"
	}
	return spec
}

// stepDetails mirrors every exposed port onto the step's card.
func stepDetails(exposed []plugin.ExposedPort) []plugin.Detail {
	details := make([]plugin.Detail, 0, len(exposed))
	for _, ep := range exposed {
		details = append(details, ep.Detail())
	}
	return details
}

// exposedPorts reports the host-reachable endpoints that this step's Up
// makes available, from its expose declarations - either published
// directly to the host, or routed through the environment's relay.
// Iterates cfg.Expose in name order, so the reported list (and the card/log
// output built from it) stays stable run to run despite Go's randomized
// map iteration.
func exposedPorts(cfg config, info container.Container, step, relaySOCKS5Addr string, relaySOCKS5UDPAddrs map[int]string) ([]plugin.ExposedPort, error) {
	out := make([]plugin.ExposedPort, 0, len(cfg.Expose))
	for _, name := range slices.Sorted(maps.Keys(cfg.Expose)) {
		e := cfg.Expose[name]
		if e.Relay {
			if relaySOCKS5Addr == "" {
				return nil, plugin.Wrap(
					fmt.Errorf("container: expose %s: %w", name, ErrNoRelay),
					"expose %q sets relay, but no relay address is available", name)
			}
			ep := plugin.ExposedPort{
				Name:     name,
				Protocol: e.Protocol,
				Upstream: plugin.Upstream{Relay: &plugin.RelayTarget{
					Relay:  relaySOCKS5Addr,
					Target: fmt.Sprintf("%s:%d", step, e.Port),
				}},
			}
			if e.Protocol == plugin.ProtocolUDP {
				if len(relaySOCKS5UDPAddrs) == 0 {
					return nil, plugin.Wrap(
						fmt.Errorf("container: expose %s: %w", name, ErrNoRelayUDPPool),
						"expose %q combines relay with udp, but the relay publishes no udp pool - check KEVIN_RELAY_UDP_POOL_SIZE", name)
				}
				ep.RelayUDPAddrs = relaySOCKS5UDPAddrs
			}
			out = append(out, ep)
			continue
		}
		upstream, ok := info.Ports[strconv.Itoa(e.Port)+"/"+e.Protocol.String()]
		if !ok {
			return nil, plugin.Wrap(
				fmt.Errorf("container: expose %s %d: the container publishes no such port: %w", e.Protocol, e.Port, ErrNoPort),
				"the container isn't listening on %s %s - check the image actually exposes it, or fix the expose block", e.Protocol, strconv.Itoa(e.Port))
		}
		out = append(out, plugin.ExposedPort{Name: name, Protocol: e.Protocol, Upstream: plugin.Upstream{Addr: upstream}})
	}
	return out, nil
}

// Down removes the container under the step's name, in either scope, whoever
// made it, since Up replaces one there. A container that is absent is not an
// error.
func (Container) Down(ctx context.Context, _ config, req *plugin.DownRequest, out plugin.Emitter) error {
	runtime := newRuntime(req.Env)
	name := containerName(req.Env.Project, req.Env.Scope, req.Step)
	if _, err := runtime.Inspect(ctx, name); errors.Is(err, container.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	out.Log("stdout", "removing "+name)
	return runtime.Remove(ctx, name)
}

// Container must keep satisfying plugin.TypedExporter.
var _ plugin.TypedExporter[config] = Container{}

// Export reports the container's deterministic name, id, network address,
// and published ports - the same shape Up's own outputs use, for a
// cross-scope "needs: [\"setup.<name>\"]" reference or a `commands:` entry's
// `run` (`docker exec -it "${needs.<step>.out.name}" sh`, for example).
// Export inspects the running container, unlike kind's Export, since
// there's no static file to read instead - it fails when the container
// hasn't come up yet or isn't running.
func (Container) Export(ctx context.Context, _ config, req *plugin.ExportRequest) (*plugin.ExportResult, error) {
	runtime := newRuntime(req.Env)
	name := containerName(req.Env.Project, req.Env.Scope, req.Step)
	info, err := runtime.Inspect(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("container: %q has no container yet, run `kevin run` or `kevin setup` first: %w", name, err)
	}
	if !info.Running {
		return nil, fmt.Errorf("container: %q: %w", name, ErrNotRunning)
	}

	return &plugin.ExportResult{
		Out:        plugin.StringMap(outputs(info.ID, name, info, req.Env.Network)),
		Containers: containerInfo(info.ID, name, info),
	}, nil
}

// engineRuntime is what the container step asks of the container engine:
// building an image, and running, inspecting and removing a container.
type engineRuntime interface {
	container.Containers
	container.Starter
	container.Images
}

// newRuntime picks the container engine that env names.
var newRuntime = func(env plugin.Env) engineRuntime { // a var so tests can substitute a fake engine
	return engines.Of(env.Engine)
}

// containerName builds the container name for one step of one scope of one
// project, with a short hash of all three to tell hyphenated names apart.
func containerName(project string, scope plugin.Scope, step string) string {
	sum := sha256.Sum256([]byte(project + "\x00" + scope.String() + "\x00" + step))
	return "kevin-" + project + "-" + scope.String() + "-" + step + "-" + hex.EncodeToString(sum[:4])
}

// buildEnv merges the environment of the step with SSL_CERT_FILE, when the
// step trusts kevin's CA. Step variables take precedence.
func buildEnv(cfg config, req *plugin.UpRequest) map[string]string {
	env := make(map[string]string, len(cfg.Env)+1)
	maps.Copy(env, cfg.Env)
	if !cfg.Proxy {
		return env
	}
	if req.Env.CAPath != "" {
		if _, ok := env["SSL_CERT_FILE"]; !ok {
			env["SSL_CERT_FILE"] = caPath
		}
	}
	return env
}

// waitRunning polls until the container runs.
// Returns [ErrExited] when the container stops first.
// Returns [context.DeadlineExceeded] when the deadline passes.
func waitRunning(ctx context.Context, runtime container.Containers, name string, deadline time.Time, out plugin.Emitter) (container.Container, error) {
	out.Progress("waiting for "+name, 0, 0)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		info, err := runtime.Inspect(ctx, name)
		if err != nil {
			return container.Container{}, err
		}
		if info.Running {
			return info, nil
		}
		if info.Exited {
			return info, fmt.Errorf("container %q exited with code %d: %w", name, info.ExitCode, ErrExited)
		}

		select {
		case <-time.After(pollInterval):
		case <-ctx.Done():
			return container.Container{}, ctx.Err() //nolint:wrapcheck // context.Canceled/DeadlineExceeded is the idiomatic bare sentinel
		}
	}
}

// outputs builds the values that a dependent step reads.
// A published port appears as "host_<port>", such as "host_80".
func outputs(id, name string, info container.Container, network string) map[string]string {
	values := map[string]string{
		"id":   id,
		"name": name,
	}
	if ip, ok := info.IPs[network]; ok {
		values["ip"] = ip
	}
	for port, addr := range info.Ports {
		values["host_"+trimProto(port)] = addr
	}
	return values
}

// trimProto turns "80/tcp" into "80".
func trimProto(port string) string {
	for i, r := range port {
		if r == '/' {
			return port[:i]
		}
	}
	return port
}
