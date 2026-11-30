package relay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/container"
)

func TestUDPPoolSize(t *testing.T) {
	t.Run("defaults to defaultUDPPoolSize when unset", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "")
		n, err := UDPPoolSize()
		require.NoError(t, err)
		assert.Equal(t, defaultUDPPoolSize, n)
	})

	t.Run("reads a configured size", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "4")
		n, err := UDPPoolSize()
		require.NoError(t, err)
		assert.Equal(t, 4, n)
	})

	t.Run("zero disables the pool", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "0")
		n, err := UDPPoolSize()
		require.NoError(t, err)
		assert.Equal(t, 0, n)
	})

	t.Run("rejects a negative size", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "-1")
		_, err := UDPPoolSize()
		require.ErrorIs(t, err, ErrInvalidUDPPoolSize)
	})

	t.Run("rejects a non-integer value", func(t *testing.T) {
		t.Setenv(UDPPoolSizeEnvVar, "many")
		_, err := UDPPoolSize()
		require.ErrorIs(t, err, ErrInvalidUDPPoolSize)
	})
}

func TestReserveUDPPublishSpecs(t *testing.T) {
	t.Run("lets the engine pick the host port when unset", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "")
		got, err := reserveUDPPublishSpecs(t.Context(), []int{40000, 40001})
		require.NoError(t, err)
		t.Cleanup(got.release)
		assert.Equal(t, []string{"127.0.0.1::40000/udp", "127.0.0.1::40001/udp"}, got.specs)
	})

	t.Run("pins a distinct free port inside the configured range", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "41000-41099")
		got, err := reserveUDPPublishSpecs(t.Context(), []int{40000, 40001})
		require.NoError(t, err)
		t.Cleanup(got.release)
		require.Len(t, got.specs, 2)
		seen := map[int]bool{}
		for i, spec := range got.specs {
			var port, target int
			_, err := fmt.Sscanf(spec, "127.0.0.1:%d:%d/udp", &port, &target)
			require.NoError(t, err, spec)
			assert.Equal(t, 40000+i, target)
			assert.GreaterOrEqual(t, port, 41000)
			assert.LessOrEqual(t, port, 41099)
			assert.False(t, seen[port], "host ports must be distinct")
			seen[port] = true
		}
	})

	t.Run("fails when the only port in the range is held", func(t *testing.T) {
		var lc net.ListenConfig
		held, err := lc.ListenPacket(t.Context(), "udp", "127.0.0.1:0")
		require.NoError(t, err)
		defer held.Close()                           //nolint:errcheck // test socket
		port := held.LocalAddr().(*net.UDPAddr).Port //nolint:errcheck // a UDP listener has a UDPAddr
		t.Setenv(UDPHostPortsEnvVar, fmt.Sprintf("%d-%d", port, port))
		_, err = reserveUDPPublishSpecs(t.Context(), []int{40000})
		require.ErrorIs(t, err, ErrUDPHostPortsExhausted)
	})

	t.Run("fails when the range has too few free ports", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "41000-41001")
		_, err := reserveUDPPublishSpecs(t.Context(), []int{40000, 40001, 40002})
		require.ErrorIs(t, err, ErrUDPHostPortsExhausted)
	})

	t.Run("ignores an invalid range when there are no ports", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "nope")
		got, err := reserveUDPPublishSpecs(t.Context(), nil)
		require.NoError(t, err)
		assert.Empty(t, got.specs)
	})

	for _, v := range []string{"41000", "a-b", "41099-41000", "0-10", "1-70000"} {
		t.Run("rejects "+v, func(t *testing.T) {
			t.Setenv(UDPHostPortsEnvVar, v)
			_, err := reserveUDPPublishSpecs(t.Context(), []int{40000})
			require.ErrorIs(t, err, ErrInvalidUDPHostPorts)
		})
	}
}

func TestUDPRelayPorts(t *testing.T) {
	assert.Equal(t, []int{40000, 40001, 40002}, udpRelayPorts(3))
	assert.Empty(t, udpRelayPorts(0))
}

func TestUDPRelayPortsArg(t *testing.T) {
	t.Run("appends the pool range when n is positive", func(t *testing.T) {
		assert.Equal(t, []string{"forward", "--udp-relay-ports", "40000-40002"}, udpRelayPortsArg(3, []string{"forward"}))
	})

	t.Run("leaves args untouched when n is zero", func(t *testing.T) {
		assert.Equal(t, []string{"forward"}, udpRelayPortsArg(0, []string{"forward"}))
	})
}

func TestUDPAddrsFromInfo(t *testing.T) {
	t.Run("extracts every udp port, trimming the /udp suffix", func(t *testing.T) {
		info := container.Container{Ports: map[string]string{
			"1080/tcp":  "127.0.0.1:54321",
			"40000/udp": "127.0.0.1:41000",
			"40001/udp": "127.0.0.1:41001",
		}}
		assert.Equal(t, map[int]string{40000: "127.0.0.1:41000", 40001: "127.0.0.1:41001"}, UDPAddrsFromInfo(info))
	})

	t.Run("reports nil when the container publishes no udp port", func(t *testing.T) {
		info := container.Container{Ports: map[string]string{"1080/tcp": "127.0.0.1:54321"}}
		assert.Nil(t, UDPAddrsFromInfo(info))
	})
}

// poolRuntime exposes only the launch seam used by RunWithUDPPool.
type poolRuntime struct {
	container.Containers

	run    func(context.Context, container.RunSpec) (string, error)
	remove func(context.Context, string) error
}

var _ container.Containers = poolRuntime{}

func (r poolRuntime) Run(ctx context.Context, spec container.RunSpec) (string, error) {
	return r.run(ctx, spec)
}

func (r poolRuntime) Remove(ctx context.Context, name string) error {
	return r.remove(ctx, name)
}

func TestRunWithUDPPool(t *testing.T) {
	for _, tt := range []struct {
		name     string
		message  string
		failures int
		wantRuns int
	}{
		{"rootless UDP collision", "rootlessport listen udp: bind: address already in use", 1, 2},
		{"TCP collision with pinned UDP", "listen tcp: bind: address already in use", 1, 2},
		{"rootful allocation collision", "Bind for 127.0.0.1 failed: port is already allocated", 1, 2},
		{"exhausts three attempts", "port is already allocated", 3, 3},
		{"unrelated failure", "image missing", 1, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(UDPHostPortsEnvVar, "41000-41999")
			failure := errors.New(tt.message)
			var runs []container.RunSpec
			var events []string
			rt := poolRuntime{
				run: func(_ context.Context, spec container.RunSpec) (string, error) {
					runs = append(runs, spec)
					events = append(events, "run")
					if len(runs) <= tt.failures {
						return "", failure
					}
					return "id", nil
				},
				remove: func(_ context.Context, name string) error {
					assert.Equal(t, "relay", name)
					events = append(events, "remove")
					return nil
				},
			}
			spec := container.RunSpec{Name: "relay", Ports: []string{"127.0.0.1::1080"}}
			id, err := RunWithUDPPool(t.Context(), rt, spec, []int{40000, 40001})
			if tt.failures >= tt.wantRuns {
				require.ErrorIs(t, err, failure)
			} else {
				require.NoError(t, err)
				assert.Equal(t, "id", id)
			}
			require.Len(t, runs, tt.wantRuns)
			assert.Equal(t, []string{"127.0.0.1::1080"}, spec.Ports)
			for i, run := range runs {
				assert.Len(t, run.Ports, 3)
				assert.Equal(t, "127.0.0.1::1080", run.Ports[0])
				assert.Equal(t, "run", events[i*2])
				if i > 0 {
					assert.Equal(t, "remove", events[i*2-1])
				}
			}
		})
	}

	t.Run("selects fresh UDP ports after a collision", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "41000-41999")
		var first string
		calls := 0
		rt := poolRuntime{
			run: func(ctx context.Context, spec container.RunSpec) (string, error) {
				calls++
				if calls == 1 {
					first = spec.Ports[0]
					var port int
					_, err := fmt.Sscanf(first, "127.0.0.1:%d:", &port)
					require.NoError(t, err)
					var lc net.ListenConfig
					held, err := lc.ListenPacket(ctx, "udp", fmt.Sprintf("127.0.0.1:%d", port))
					require.NoError(t, err)
					t.Cleanup(func() { _ = held.Close() })
					return "", errors.New("address already in use")
				}
				assert.NotEqual(t, first, spec.Ports[0])
				return "id", nil
			},
			remove: func(context.Context, string) error { return nil },
		}
		_, err := RunWithUDPPool(t.Context(), rt, container.RunSpec{}, []int{40000})
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
	})

	t.Run("does not retry a canceled run", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "41000-41999")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		failure := errors.New("address already in use")
		rt := poolRuntime{run: func(context.Context, container.RunSpec) (string, error) {
			cancel()
			return "", failure
		}}
		_, err := RunWithUDPPool(ctx, rt, container.RunSpec{}, []int{40000})
		require.ErrorIs(t, err, failure)
	})

	t.Run("reserves through Run and releases afterwards", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "41000-41999")
		var selected string
		rt := poolRuntime{run: func(ctx context.Context, spec container.RunSpec) (string, error) {
			selected = spec.Ports[0]
			var port int
			_, err := fmt.Sscanf(selected, "127.0.0.1:%d:", &port)
			require.NoError(t, err)
			t.Setenv(UDPHostPortsEnvVar, fmt.Sprintf("%d-%d", port, port))
			_, err = reserveUDPPublishSpecs(ctx, []int{40000})
			require.ErrorIs(t, err, ErrUDPHostPortsExhausted)
			return "id", nil
		}}
		_, err := RunWithUDPPool(t.Context(), rt, container.RunSpec{}, []int{40000})
		require.NoError(t, err)
		pool, err := reserveUDPPublishSpecs(t.Context(), []int{40000})
		require.NoError(t, err)
		t.Cleanup(pool.release)
		assert.Equal(t, []string{selected}, pool.specs)
	})

	t.Run("overlapping runs hold distinct reservations until each returns", testOverlappingUDPPoolRuns)

	t.Run("leaves engine chosen retries to the runtime", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "")
		failure := errors.New("address already in use")
		calls := 0
		rt := poolRuntime{run: func(_ context.Context, spec container.RunSpec) (string, error) {
			calls++
			assert.Equal(t, []string{"127.0.0.1::40000/udp"}, spec.Ports)
			return "", failure
		}}
		_, err := RunWithUDPPool(t.Context(), rt, container.RunSpec{}, []int{40000})
		require.ErrorIs(t, err, failure)
		assert.Equal(t, 1, calls)
	})

	t.Run("releases failed reservations and reports removal failure", func(t *testing.T) {
		t.Setenv(UDPHostPortsEnvVar, "41000-41999")
		failure := errors.New("address already in use")
		removeErr := errors.New("remove refused")
		rt := poolRuntime{
			run:    func(context.Context, container.RunSpec) (string, error) { return "", failure },
			remove: func(context.Context, string) error { return removeErr },
		}
		_, err := RunWithUDPPool(t.Context(), rt, container.RunSpec{}, []int{40000})
		require.ErrorIs(t, err, failure)
		require.ErrorIs(t, err, removeErr)
		udpReservations.mu.Lock()
		defer udpReservations.mu.Unlock()
		assert.Empty(t, udpReservations.ports)
	})
}

func testOverlappingUDPPoolRuns(t *testing.T) {
	t.Setenv(UDPHostPortsEnvVar, "41000-41999")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	failure := errors.New("image missing")
	start := make(chan struct{})
	entered := make(chan container.RunSpec, 2)
	finish := []chan struct{}{make(chan struct{}), make(chan struct{})}
	type result struct {
		id  string
		err error
	}
	want := []result{{id: "id"}, {err: failure}}
	done := []chan result{make(chan result, 1), make(chan result, 1)}
	for i := range 2 {
		rt := poolRuntime{run: func(ctx context.Context, spec container.RunSpec) (string, error) {
			entered <- spec
			select {
			case <-finish[i]:
				return want[i].id, want[i].err
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}}
		wg.Go(func() {
			<-start
			id, err := RunWithUDPPool(ctx, rt, container.RunSpec{Name: strconv.Itoa(i)}, udpRelayPorts(16))
			done[i] <- result{id: id, err: err}
		})
	}
	close(start)

	ports := make(map[string][]int)
	seen := make(map[int]bool)
	for range 2 {
		select {
		case spec := <-entered:
			require.Len(t, spec.Ports, 16)
			for _, publish := range spec.Ports {
				var port, target int
				_, err := fmt.Sscanf(publish, "127.0.0.1:%d:%d/udp", &port, &target)
				require.NoError(t, err)
				assert.False(t, seen[port], "overlapping runs must select distinct host ports")
				seen[port] = true
				ports[spec.Name] = append(ports[spec.Name], port)
			}
		case <-ctx.Done():
			require.FailNow(t, "both runtime calls must enter before either is released", ctx.Err())
		}
	}
	udpReservations.mu.Lock()
	for port := range seen {
		assert.True(t, udpReservations.ports[port], "port %d must remain reserved while Run is blocked", port)
	}
	udpReservations.mu.Unlock()

	for i := range 2 {
		close(finish[i])
		select {
		case got := <-done[i]:
			require.ErrorIs(t, got.err, want[i].err)
			assert.Equal(t, want[i].id, got.id)
		case <-ctx.Done():
			require.FailNow(t, "released runtime call must return", ctx.Err())
		}
		udpReservations.mu.Lock()
		for name, selected := range ports {
			for _, port := range selected {
				assert.Equal(t, i == 0 && name == "1", udpReservations.ports[port], "reservation for port %d", port)
			}
		}
		udpReservations.mu.Unlock()
	}
}

func TestUDPReservations(t *testing.T) {
	t.Setenv(UDPHostPortsEnvVar, "41000-41999")
	first, err := reserveUDPPublishSpecs(t.Context(), udpRelayPorts(16))
	require.NoError(t, err)
	t.Cleanup(first.release)
	second, err := reserveUDPPublishSpecs(t.Context(), udpRelayPorts(16))
	require.NoError(t, err)
	t.Cleanup(second.release)
	for _, port := range second.hostPorts {
		assert.NotContains(t, first.hostPorts, port)
		assert.GreaterOrEqual(t, port, 41000)
		assert.LessOrEqual(t, port, 41999)
	}
}
