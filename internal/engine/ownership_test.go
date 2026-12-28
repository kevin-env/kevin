package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/step"
)

var (
	ownerDB  = config.StepID{Scope: config.ScopeSetup, Name: "db"}
	ownerAPI = config.StepID{Scope: config.ScopeEnv, Name: "api"}
)

func TestLoadOwnership(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{name: "an empty file"},
		{name: "a corrupt file", content: "{not json"},
		{name: "an older version", content: `{"version":1,"entries":[{"scope":"setup","step":"db","key":"k","state":"created"}]}`},
		{name: "a file with no version", content: `{"entries":[{"scope":"setup","step":"db","key":"k","state":"created"}]}`},
		{name: "unusable entries", content: `{"version":2,"entries":[
			{"scope":"other","step":"db","key":"k","state":"created"},
			{"scope":"setup","step":"","key":"k","state":"created"},
			{"scope":"setup","step":"db","key":"","state":"created"},
			{"scope":"setup","step":"db","key":"k","state":"lost"},
			{"scope":"setup","step":"db","key":"k","state":"absent"}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name+" starts empty and is replaced", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ownershipFileName)
			require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))

			s := loadOwnership(t.Context(), path)

			assert.Nil(t, s.Entries(ownerDB))
			require.NoError(t, s.Declare(ownerAPI, []string{"k"}))
			entry := step.Ownership{Key: "k", State: step.OwnershipStateCreating}
			require.NoError(t, s.Update(ownerAPI, entry))
			assert.Equal(t, []step.Ownership{entry}, loadOwnership(t.Context(), path).Entries(ownerAPI))
		})
	}

	t.Run("a missing file starts empty and nothing is written until an entry changes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state", ownershipFileName)

		s := loadOwnership(t.Context(), path)
		require.NoError(t, s.Declare(ownerDB, []string{"k"}))
		require.NoError(t, s.Set(ownerDB, nil))
		s.Forget(ownerDB)
		s.Drop(ownerDB, "k")

		assert.Nil(t, s.Entries(ownerDB))
		assert.NoFileExists(t, path)
	})

	t.Run("an unreadable file starts empty", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ownershipFileName)
		require.NoError(t, os.Mkdir(path, 0o700))

		s := loadOwnership(t.Context(), path)

		assert.Nil(t, s.Entries(ownerDB))
		require.NoError(t, s.Update(ownerDB, step.Ownership{Key: "k", State: step.OwnershipStateCreated}))
		assert.Len(t, s.Entries(ownerDB), 1, "a failed save keeps the entry in memory")
	})
}

func TestOwnershipSave(t *testing.T) {
	t.Run("writes both scopes in order and leaves no temporary file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, ownershipFileName)
		s := loadOwnership(t.Context(), path)

		require.NoError(t, s.Update(ownerAPI, step.Ownership{Key: "b", State: step.OwnershipStateCreating}))
		require.NoError(t, s.Update(ownerAPI, step.Ownership{Key: "a", State: step.OwnershipStateCreating}))
		require.NoError(t, s.Update(ownerDB, step.Ownership{Key: "c", Identity: []string{"n2", "n1", "n2"}, State: step.OwnershipStateCreated}))

		b, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.JSONEq(t, `{"version":2,"entries":[
			{"scope":"setup","step":"db","key":"c","identity":["n1","n2"],"state":"created"},
			{"scope":"env","step":"api","key":"a","state":"creating"},
			{"scope":"env","step":"api","key":"b","state":"creating"}]}`, string(b))
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, files, 1)

		reloaded := loadOwnership(t.Context(), path)
		assert.Equal(t, s.Entries(ownerAPI), reloaded.Entries(ownerAPI))
		assert.Equal(t, s.Entries(ownerDB), reloaded.Entries(ownerDB))
	})

	t.Run("a failed save keeps the previous file", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes to a read-only directory")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, ownershipFileName)
		s := loadOwnership(t.Context(), path)
		first := step.Ownership{Key: "k", State: step.OwnershipStateCreating}
		require.NoError(t, s.Update(ownerDB, first))
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		require.NoError(t, s.Update(ownerDB, step.Ownership{Key: "k", State: step.OwnershipStateCreated}))

		assert.Equal(t, []step.Ownership{first}, loadOwnership(t.Context(), path).Entries(ownerDB))
	})
}

func TestOwnershipDeclare(t *testing.T) {
	newStore := func(t *testing.T) *ownershipStore {
		t.Helper()
		return loadOwnership(t.Context(), filepath.Join(t.TempDir(), ownershipFileName))
	}
	entry := step.Ownership{Key: "k", State: step.OwnershipStateCreated}

	t.Run("a key another step declared is a conflict that names both", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.Declare(ownerDB, []string{"k"}))

		err := s.Declare(ownerAPI, []string{"free", "k"})

		require.ErrorIs(t, err, ErrOwnershipConflict)
		require.EqualError(t, err, `env.api: ownership key "k" is already owned by setup.db: engine: ownership conflict`)
		require.NoError(t, s.Declare(ownerDB, []string{"k", "free"}), "a refused declaration registers nothing")
	})

	t.Run("the setup scope is refused a key an env step declared", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.Declare(ownerAPI, []string{"k"}))

		require.EqualError(t, s.Declare(ownerDB, []string{"k"}),
			`setup.db: ownership key "k" is already owned by env.api: engine: ownership conflict`)
	})

	t.Run("the same name in the other scope is another step", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.Declare(ownerDB, []string{"k"}))

		require.ErrorIs(t, s.Declare(config.StepID{Scope: config.ScopeEnv, Name: "db"}, []string{"k"}), ErrOwnershipConflict)
	})

	t.Run("an entry another step recorded in an earlier run blocks nothing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ownershipFileName)
		require.NoError(t, loadOwnership(t.Context(), path).Update(ownerDB, entry))
		s := loadOwnership(t.Context(), path)

		require.NoError(t, s.Declare(ownerAPI, []string{"k"}))
		require.NoError(t, s.Update(ownerAPI, entry))

		assert.Equal(t, []step.Ownership{entry}, s.Entries(ownerDB), "the evidence stays with its own step")
		assert.Equal(t, []step.Ownership{entry}, s.Entries(ownerAPI))
	})

	t.Run("a key another step reported in this run is a conflict", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ownershipFileName)
		require.NoError(t, loadOwnership(t.Context(), path).Update(ownerDB, entry))
		s := loadOwnership(t.Context(), path)
		require.NoError(t, s.Update(ownerDB, entry), "an unchanged report still counts")

		require.ErrorIs(t, s.Declare(ownerAPI, []string{"k"}), ErrOwnershipConflict)
	})

	t.Run("a step may declare again, and releases a key it no longer names", func(t *testing.T) {
		s := newStore(t)
		require.NoError(t, s.Declare(ownerDB, []string{"held", "k"}))
		require.NoError(t, s.Update(ownerDB, step.Ownership{Key: "held", State: step.OwnershipStateCreated}))
		require.NoError(t, s.Declare(ownerDB, []string{"held", "k"}))
		require.NoError(t, s.Declare(ownerDB, []string{"held"}))

		require.NoError(t, s.Declare(ownerAPI, []string{"k"}))
	})
}

func TestOwnershipUndeclared(t *testing.T) {
	entry := step.Ownership{Key: "k", State: step.OwnershipStateCreating}
	const refused = `env.api: ownership key "k" is already owned by setup.db: engine: ownership conflict`
	newStore := func(t *testing.T) (*ownershipStore, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), ownershipFileName)
		return loadOwnership(t.Context(), path), path
	}
	report := map[string]func(*ownershipStore, config.StepID) error{
		"Update": func(s *ownershipStore, id config.StepID) error { return s.Update(id, entry) },
		"Set":    func(s *ownershipStore, id config.StepID) error { return s.Set(id, []step.Ownership{entry}) },
	}

	for name, call := range report {
		t.Run(name+" accepts and records a key nothing else claims", func(t *testing.T) {
			s, path := newStore(t)

			require.NoError(t, call(s, ownerAPI))

			assert.Equal(t, []step.Ownership{entry}, loadOwnership(t.Context(), path).Entries(ownerAPI))
			require.ErrorIs(t, s.Declare(ownerDB, []string{"k"}), ErrOwnershipConflict)
		})

		t.Run(name+" does not record a key another step only declared, and conflicts", func(t *testing.T) {
			s, path := newStore(t)
			require.NoError(t, s.Declare(ownerDB, []string{"k"}))

			require.EqualError(t, call(s, ownerAPI), refused)

			assert.Nil(t, loadOwnership(t.Context(), path).Entries(ownerAPI))
			require.NoError(t, s.Declare(ownerDB, []string{"k"}), "the declarer keeps its key")
			require.NoError(t, call(s, ownerDB), "and may report it")
			require.EqualError(t, call(s, ownerAPI), refused)
			assert.Equal(t, []step.Ownership{entry}, loadOwnership(t.Context(), path).Entries(ownerDB))
		})

		t.Run(name+" counts a refused report after the declarer releases the key", func(t *testing.T) {
			s, _ := newStore(t)
			require.NoError(t, s.Declare(ownerDB, []string{"k"}))
			require.ErrorIs(t, call(s, ownerAPI), ErrOwnershipConflict)

			s.Forget(ownerDB)

			require.ErrorIs(t, s.Declare(ownerDB, []string{"k"}), ErrOwnershipConflict)
		})

		t.Run(name+" drops a key another step reported, and conflicts", func(t *testing.T) {
			s, path := newStore(t)
			require.NoError(t, s.Declare(ownerDB, []string{"k"}))
			require.NoError(t, s.Update(ownerDB, entry))

			require.EqualError(t, call(s, ownerAPI), refused)

			assert.Nil(t, loadOwnership(t.Context(), path).Entries(ownerAPI))
			assert.Equal(t, []step.Ownership{entry}, s.Entries(ownerDB))
		})
	}

	t.Run("Set releases a report the step no longer makes", func(t *testing.T) {
		s, _ := newStore(t)
		require.NoError(t, s.Update(ownerDB, entry))

		require.NoError(t, s.Set(ownerDB, nil))

		require.NoError(t, s.Declare(ownerAPI, []string{"k"}))
	})

	t.Run("Set keeps the entries that do not conflict", func(t *testing.T) {
		s, _ := newStore(t)
		require.NoError(t, s.Update(ownerDB, entry))
		free := step.Ownership{Key: "l", State: step.OwnershipStateCreated}

		require.ErrorIs(t, s.Set(ownerAPI, []step.Ownership{entry, free}), ErrOwnershipConflict)

		assert.Equal(t, []step.Ownership{free}, s.Entries(ownerAPI))
	})
}

func TestOwnershipLostConflict(t *testing.T) {
	mine := step.Ownership{Key: "k", Identity: []string{"declarer"}, State: step.OwnershipStateCreated}
	earlier := step.Ownership{Key: "k", Identity: []string{"intruder"}, State: step.OwnershipStateCreated}
	other := step.Ownership{Key: "l", State: step.OwnershipStateCreated}
	// newStore loads a record in which both steps hold "k" from an earlier run,
	// and the env step also holds "l".
	newStore := func(t *testing.T) (*ownershipStore, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), ownershipFileName)
		before := loadOwnership(t.Context(), path)
		require.NoError(t, before.Set(ownerAPI, []step.Ownership{earlier, other}))
		require.NoError(t, loadOwnership(t.Context(), path).Update(ownerDB, mine))
		return loadOwnership(t.Context(), path), path
	}
	assertLost := func(t *testing.T, s *ownershipStore, path string, loser, winner config.StepID, kept, won []step.Ownership) {
		t.Helper()
		assert.Equal(t, kept, s.Entries(loser))
		assert.Equal(t, won, s.Entries(winner))
		reloaded := loadOwnership(t.Context(), path)
		assert.Equal(t, kept, reloaded.Entries(loser), "the removal is saved")
		assert.Equal(t, won, reloaded.Entries(winner))
	}

	t.Run("a refused declaration removes the entry of every conflicting key", func(t *testing.T) {
		_, path := newStore(t)
		require.NoError(t, loadOwnership(t.Context(), path).Update(ownerAPI, step.Ownership{Key: "m", State: step.OwnershipStateCreated}))
		s := loadOwnership(t.Context(), path)
		require.NoError(t, s.Declare(ownerDB, []string{"k", "m"}))

		require.EqualError(t, s.Declare(ownerAPI, []string{"l", "k", "m"}),
			`env.api: ownership key "k" is already owned by setup.db: engine: ownership conflict`)

		assertLost(t, s, path, ownerAPI, ownerDB, []step.Ownership{other}, []step.Ownership{mine})
	})

	reports := map[string]func(*ownershipStore) error{
		"Update": func(s *ownershipStore) error { return s.Update(ownerAPI, earlier) },
		"Set":    func(s *ownershipStore) error { return s.Set(ownerAPI, []step.Ownership{earlier, other}) },
	}
	for name, call := range reports {
		t.Run(name+" after the declaration removes the intruder's entry", func(t *testing.T) {
			s, path := newStore(t)
			require.NoError(t, s.Declare(ownerDB, []string{"k"}))

			require.ErrorIs(t, call(s), ErrOwnershipConflict)

			assertLost(t, s, path, ownerAPI, ownerDB, []step.Ownership{other}, []step.Ownership{mine})
		})

		t.Run(name+" of a key the declarer already reported removes the intruder's entry", func(t *testing.T) {
			s, path := newStore(t)
			require.NoError(t, s.Declare(ownerDB, []string{"k"}))
			require.NoError(t, s.Update(ownerDB, mine))

			require.ErrorIs(t, call(s), ErrOwnershipConflict)

			assertLost(t, s, path, ownerAPI, ownerDB, []step.Ownership{other}, []step.Ownership{mine})
		})

		t.Run(name+" before the declaration refuses the declarer, which loses its entry", func(t *testing.T) {
			s, path := newStore(t)
			require.NoError(t, call(s))

			require.EqualError(t, s.Declare(ownerDB, []string{"k"}),
				`setup.db: ownership key "k" is already owned by env.api: engine: ownership conflict`)

			assertLost(t, s, path, ownerDB, ownerAPI, nil, []step.Ownership{earlier, other})
		})
	}
}

func TestOwnershipAbsent(t *testing.T) {
	creating := step.Ownership{Key: "k", State: step.OwnershipStateCreating}
	absent := step.Ownership{Key: "k", State: step.OwnershipStateAbsent}
	other := step.Ownership{Key: "l", State: step.OwnershipStateCreated}
	newStore := func(t *testing.T) (*ownershipStore, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), ownershipFileName)
		return loadOwnership(t.Context(), path), path
	}

	t.Run("Update removes the entry, saves, and keeps the declaration", func(t *testing.T) {
		s, path := newStore(t)
		require.NoError(t, s.Declare(ownerDB, []string{"k"}))
		require.NoError(t, s.Set(ownerDB, []step.Ownership{creating, other}))

		require.NoError(t, s.Update(ownerDB, absent))

		assert.Equal(t, []step.Ownership{other}, s.Entries(ownerDB))
		assert.Equal(t, []step.Ownership{other}, loadOwnership(t.Context(), path).Entries(ownerDB))
		require.ErrorIs(t, s.Declare(ownerAPI, []string{"k"}), ErrOwnershipConflict)
	})

	t.Run("Update removes an entry of an earlier run", func(t *testing.T) {
		s, path := newStore(t)
		require.NoError(t, s.Update(ownerDB, creating))
		s = loadOwnership(t.Context(), path)

		require.NoError(t, s.Update(ownerDB, absent))

		assert.Nil(t, loadOwnership(t.Context(), path).Entries(ownerDB))
	})

	t.Run("Update releases a key the step reported without declaring it", func(t *testing.T) {
		s, _ := newStore(t)
		require.NoError(t, s.Update(ownerDB, creating))

		require.NoError(t, s.Update(ownerDB, absent))

		require.NoError(t, s.Declare(ownerAPI, []string{"k"}))
	})

	t.Run("an unknown key is a no-op", func(t *testing.T) {
		s, path := newStore(t)

		require.NoError(t, s.Update(ownerDB, absent))
		require.NoError(t, s.Set(ownerDB, []step.Ownership{absent}))

		assert.Nil(t, s.Entries(ownerDB))
		assert.NoFileExists(t, path)
	})

	t.Run("a key of another step is left alone, without a conflict", func(t *testing.T) {
		s, path := newStore(t)
		require.NoError(t, s.Declare(ownerDB, []string{"k"}))
		require.NoError(t, s.Update(ownerDB, creating))

		require.NoError(t, s.Update(ownerAPI, absent))
		require.NoError(t, s.Set(ownerAPI, []step.Ownership{absent}))

		assert.Equal(t, []step.Ownership{creating}, loadOwnership(t.Context(), path).Entries(ownerDB))
		require.ErrorIs(t, s.Declare(ownerAPI, []string{"k"}), ErrOwnershipConflict)
	})

	for name, entries := range map[string][]step.Ownership{
		"alone":                     {absent, other},
		"after an entry of the key": {creating, other, absent},
	} {
		t.Run("Set records nothing for an absent entry "+name, func(t *testing.T) {
			s, path := newStore(t)
			require.NoError(t, s.Update(ownerDB, creating))

			require.NoError(t, s.Set(ownerDB, entries))

			assert.Equal(t, []step.Ownership{other}, s.Entries(ownerDB))
			assert.Equal(t, []step.Ownership{other}, loadOwnership(t.Context(), path).Entries(ownerDB))
			require.NoError(t, s.Declare(ownerAPI, []string{"k"}))
		})
	}
}

func TestExportOwnership(t *testing.T) {
	setupEntry := step.Ownership{Key: "s", State: step.OwnershipStateCreated}
	envEntry := step.Ownership{Key: "e", State: step.OwnershipStateCreating}
	const src = `
setup: db: uses: "echo:echo"
env: db: uses: "echo:echo"
commands: c: {needs: ["db", "setup.db"], run: ["c"]}
`
	// exports returns a run of the env scope, and the entries each of its
	// exports carried, by scope.
	exports := func(t *testing.T) (*run, map[config.Scope][]step.Ownership) {
		t.Helper()
		got := map[config.Scope][]step.Ownership{}
		plugin := newMockstepPlugin(t)
		plugin.EXPECT().Export(mock.Anything, mock.Anything).RunAndReturn(
			func(_ context.Context, req step.ExportRequest) (step.ExportResult, error) {
				got[req.Env.Scope] = req.Ownership
				return step.ExportResult{}, nil
			})
		r := commandRun(t, src, plugin)
		r.env.Scope = config.ScopeEnv
		return r, got
	}
	recorded := func(t *testing.T) *ownershipStore {
		t.Helper()
		path := filepath.Join(t.TempDir(), ownershipFileName)
		before := loadOwnership(t.Context(), path)
		require.NoError(t, before.Update(config.StepID{Scope: config.ScopeSetup, Name: "db"}, setupEntry))
		require.NoError(t, before.Update(config.StepID{Scope: config.ScopeEnv, Name: "db"}, envEntry))
		return loadOwnership(t.Context(), path)
	}

	t.Run("a command need carries the entries of its own step", func(t *testing.T) {
		r, got := exports(t)
		r.ownership = recorded(t)

		_, err := r.planCommand(t.Context(), "c")

		require.NoError(t, err)
		assert.Equal(t, map[config.Scope][]step.Ownership{
			config.ScopeSetup: {setupEntry}, config.ScopeEnv: {envEntry},
		}, got)
	})

	t.Run("an export of a step of the session carries its entries", func(t *testing.T) {
		r, got := exports(t)
		r.ownership = recorded(t)

		_, err := r.Export(t.Context(), "env.db")

		require.NoError(t, err)
		assert.Equal(t, []step.Ownership{envEntry}, got[config.ScopeEnv])
	})

	corrupt := func(t *testing.T) *ownershipStore {
		t.Helper()
		path := filepath.Join(t.TempDir(), ownershipFileName)
		require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
		return loadOwnership(t.Context(), path)
	}
	for name, store := range map[string]func(*testing.T) *ownershipStore{
		"without a store":       func(*testing.T) *ownershipStore { return nil },
		"with a corrupt record": corrupt,
	} {
		t.Run("exports carry no entries "+name, func(t *testing.T) {
			r, got := exports(t)
			r.ownership = store(t)

			_, err := r.planCommand(t.Context(), "c")

			require.NoError(t, err)
			assert.Equal(t, map[config.Scope][]step.Ownership{config.ScopeSetup: nil, config.ScopeEnv: nil}, got)
		})
	}
}

func TestOwnershipUndeclaredSteps(t *testing.T) {
	entry := step.Ownership{Key: "k", State: step.OwnershipStateCreated}
	path := func(t *testing.T) string {
		t.Helper()
		return filepath.Join(t.TempDir(), ownershipFileName)
	}

	t.Run("the record of a step that this run does not declare survives a save", func(t *testing.T) {
		p := path(t)
		other := config.StepID{Scope: config.ScopeSetup, Name: "other-tags"}
		require.NoError(t, loadOwnership(t.Context(), p).Update(other, entry))

		s := loadOwnership(t.Context(), p)
		require.NoError(t, s.Update(ownerAPI, step.Ownership{Key: "api", State: step.OwnershipStateCreated}))

		reloaded := loadOwnership(t.Context(), p)
		assert.Equal(t, []step.Ownership{entry}, reloaded.Entries(other))
		assert.NotNil(t, reloaded.Entries(ownerAPI))
	})

	t.Run("the record of a step is dropped once its Down succeeded", func(t *testing.T) {
		p := path(t)
		other := config.StepID{Scope: config.ScopeSetup, Name: "other-tags"}
		s := loadOwnership(t.Context(), p)
		require.NoError(t, s.Update(other, entry))

		s.Forget(other)

		assert.Nil(t, loadOwnership(t.Context(), p).Entries(other))
	})

	t.Run("an entry of an undeclared step does not block a declared one", func(t *testing.T) {
		p := path(t)
		other := config.StepID{Scope: config.ScopeSetup, Name: "other-tags"}
		require.NoError(t, loadOwnership(t.Context(), p).Update(other, entry))

		s := loadOwnership(t.Context(), p)

		require.NoError(t, s.Declare(ownerAPI, []string{"k"}))
		require.NoError(t, s.Update(ownerAPI, entry))
	})
}

func TestOwnershipEntries(t *testing.T) {
	creating := step.Ownership{Key: "a", State: step.OwnershipStateCreating}
	created := step.Ownership{Key: "a", Identity: []string{"abc"}, State: step.OwnershipStateCreated}
	other := step.Ownership{Key: "b", State: step.OwnershipStateCreated}
	newStore := func(t *testing.T) (*ownershipStore, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), ownershipFileName)
		s := loadOwnership(t.Context(), path)
		require.NoError(t, s.Update(ownerDB, other))
		require.NoError(t, s.Update(ownerDB, creating))
		return s, path
	}

	t.Run("Update replaces the entry of the same key", func(t *testing.T) {
		s, path := newStore(t)
		require.NoError(t, s.Update(ownerDB, created))

		assert.Equal(t, []step.Ownership{created, other}, loadOwnership(t.Context(), path).Entries(ownerDB))
	})

	t.Run("an identity is stored sorted and without duplicates", func(t *testing.T) {
		s, path := newStore(t)
		reported := []string{"n2", "n1", "n2"}
		want := []step.Ownership{{Key: "a", Identity: []string{"n1", "n2"}, State: step.OwnershipStateCreated}, other}

		require.NoError(t, s.Update(ownerDB, step.Ownership{Key: "a", Identity: reported, State: step.OwnershipStateCreated}))

		assert.Equal(t, want, s.Entries(ownerDB))
		assert.Equal(t, want, loadOwnership(t.Context(), path).Entries(ownerDB))
		assert.Equal(t, []string{"n2", "n1", "n2"}, reported, "the report is not reordered in place")

		require.NoError(t, s.Set(ownerDB, []step.Ownership{{Key: "a", Identity: reported, State: step.OwnershipStateCreated}, other}))
		assert.Equal(t, want, s.Entries(ownerDB))
	})

	t.Run("a stored identity is normalized when it is loaded", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ownershipFileName)
		require.NoError(t, os.WriteFile(path, []byte(`{"version":2,"entries":[
			{"scope":"setup","step":"db","key":"a","identity":["n2","n1","n1"],"state":"created"}]}`), 0o600))

		assert.Equal(t, []string{"n1", "n2"}, loadOwnership(t.Context(), path).Entries(ownerDB)[0].Identity)
	})

	t.Run("Update ignores an incomplete entry", func(t *testing.T) {
		s, _ := newStore(t)
		require.NoError(t, s.Update(ownerDB, step.Ownership{State: step.OwnershipStateCreated}))
		require.NoError(t, s.Update(ownerDB, step.Ownership{Key: "a"}))

		assert.Equal(t, []step.Ownership{creating, other}, s.Entries(ownerDB))
	})

	t.Run("Set drops the entries the step no longer reports", func(t *testing.T) {
		s, path := newStore(t)
		require.NoError(t, s.Set(ownerDB, []step.Ownership{created, {Key: "incomplete"}}))
		assert.Equal(t, []step.Ownership{created}, loadOwnership(t.Context(), path).Entries(ownerDB))

		require.NoError(t, s.Set(ownerDB, nil))
		assert.Nil(t, loadOwnership(t.Context(), path).Entries(ownerDB))
	})

	t.Run("Drop removes one entry and keeps the declaration", func(t *testing.T) {
		s, path := newStore(t)
		require.NoError(t, s.Declare(ownerDB, []string{"a"}))
		s.Drop(ownerDB, "a")

		assert.Equal(t, []step.Ownership{other}, loadOwnership(t.Context(), path).Entries(ownerDB))
		require.ErrorIs(t, s.Declare(ownerAPI, []string{"a"}), ErrOwnershipConflict)
		s.Drop(ownerDB, "b")
		assert.Nil(t, loadOwnership(t.Context(), path).Entries(ownerDB))
	})

	t.Run("Forget removes the entries and declarations of one step", func(t *testing.T) {
		s, path := newStore(t)
		kept := step.Ownership{Key: "c", State: step.OwnershipStateCreated}
		require.NoError(t, s.Update(ownerAPI, kept))
		require.NoError(t, s.Declare(ownerDB, []string{"a"}))

		s.Forget(ownerDB)

		reloaded := loadOwnership(t.Context(), path)
		assert.Nil(t, reloaded.Entries(ownerDB))
		assert.Equal(t, []step.Ownership{kept}, reloaded.Entries(ownerAPI))
		require.NoError(t, s.Declare(ownerAPI, []string{"a"}))
	})

	t.Run("a nil store holds nothing and accepts everything", func(t *testing.T) {
		var s *ownershipStore

		require.NoError(t, s.Declare(ownerDB, []string{"k"}))
		require.NoError(t, s.Update(ownerDB, creating))
		require.NoError(t, s.Set(ownerDB, []step.Ownership{creating}))
		s.Drop(ownerDB, "a")
		s.Forget(ownerDB)
		assert.Nil(t, s.Entries(ownerDB))
	})
}

func TestOwnershipConcurrency(t *testing.T) {
	t.Run("concurrent declarations and updates are all stored", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), ownershipFileName)
		s := loadOwnership(t.Context(), path)
		var wg sync.WaitGroup
		var winners sync.Map
		ids := make([]config.StepID, 8)
		errs := make([]error, len(ids))
		reportErrs := make([]error, len(ids))
		for i := range ids {
			ids[i] = config.StepID{Scope: config.ScopeEnv, Name: fmt.Sprintf("s%d", i)}
			wg.Go(func() {
				own := fmt.Sprintf("k%d", i)
				errs[i] = s.Declare(ids[i], []string{own})
				reportErrs[i] = errors.Join(
					s.Update(ids[i], step.Ownership{Key: own, State: step.OwnershipStateCreating}),
					s.Update(ids[i], step.Ownership{Key: own, State: step.OwnershipStateCreated}),
				)
				_ = s.Entries(ids[i])
				if s.Declare(config.StepID{Scope: config.ScopeSetup, Name: ids[i].Name}, []string{"shared"}) == nil {
					winners.Store(i, true)
				}
			})
		}
		wg.Wait()

		for _, err := range errs {
			require.NoError(t, err)
		}
		for _, err := range reportErrs {
			require.NoError(t, err)
		}
		won := 0
		winners.Range(func(any, any) bool { won++; return true })
		assert.Equal(t, 1, won, "one step gets a contested key")
		reloaded := loadOwnership(t.Context(), path)
		for i, id := range ids {
			assert.Equal(t, []step.Ownership{{Key: fmt.Sprintf("k%d", i), State: step.OwnershipStateCreated}}, reloaded.Entries(id))
		}
	})
}
