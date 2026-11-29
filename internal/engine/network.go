package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/kevin-env/kevin/internal/container"
)

// IPv6Mode selects whether the project network has IPv6 addressing.
type IPv6Mode int

const (
	// IPv6Auto asks for a dual-stack network and falls back to IPv4 only
	// when the engine cannot create one.
	IPv6Auto IPv6Mode = iota

	// IPv6Off creates an IPv4-only network.
	IPv6Off
)

// String returns the name that selects m: "auto" or "off".
func (m IPv6Mode) String() string {
	if m == IPv6Off {
		return "off"
	}
	return "auto"
}

// createNetwork creates the project network named name. In [IPv6Auto] mode a
// failed dual-stack create is retried as IPv4-only.
func createNetwork(ctx context.Context, rt networkPreparer, name string, labels map[string]string, mode IPv6Mode) error {
	opts := container.NetworkOptions{Labels: labels, IPv6: mode != IPv6Off}
	err := rt.NetworkCreate(ctx, name, opts)
	if err == nil || !opts.IPv6 {
		return err
	}
	// The engine's kernel can have IPv6 turned off. kevin cannot check that
	// itself, because the daemon may run in a VM or on another host.
	opts.IPv6 = false
	if v4Err := rt.NetworkCreate(ctx, name, opts); v4Err != nil {
		return errors.Join(err, fmt.Errorf("engine: retry without IPv6: %w", v4Err))
	}
	log.Ctx(ctx).Warn("IPv6 network unavailable, using IPv4 only; --ipv6=off or KEVIN_IPV6=off skips the attempt", "network", name, "error", err)
	return nil
}
