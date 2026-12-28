package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/kevin-env/kevin/internal/config"
	"github.com/kevin-env/kevin/internal/step"
)

// ownershipFileName holds what the steps of one environment reported they
// own, relative to the workspace.
const ownershipFileName = "ownership.json"

// ownershipVersion is the layout of ownershipFileName. A file of any other
// version is ignored: the record is a cache, so there is nothing to migrate.
const ownershipVersion = 2

// ownershipFile is the on-disk shape of ownershipFileName.
type ownershipFile struct {
	Version int               `json:"version"`
	Entries []ownershipRecord `json:"entries"`
}

// ownershipRecord is one entry of one step on disk.
type ownershipRecord struct {
	Scope    string   `json:"scope"`
	Step     string   `json:"step"`
	Key      string   `json:"key"`
	Identity []string `json:"identity,omitempty"`
	State    string   `json:"state"`
}

// The on-disk names of the ownership states.
const (
	recordCreating = "creating"
	recordCreated  = "created"
)

// ownershipStore is the advisory record of what each step owns, saved on
// every change, plus the keys each step declared and reported in this
// session. Only those two can conflict: an entry loaded from disk is evidence
// for its own step and blocks no other. A step that hits a conflict on a key
// holds no entry for it, so that its Down cannot act on the key with evidence
// from the record. A failed save is logged and never fails a step, because what
// exists on the machine overrides the record. A nil *ownershipStore is valid:
// it holds nothing and accepts everything. The zero value is not usable. Call
// [loadOwnership]. An ownershipStore is safe for concurrent use.
type ownershipStore struct {
	path   string
	logger *slog.Logger

	// mu also covers the file write, so an older snapshot never replaces a
	// newer one.
	mu   sync.Mutex
	held map[config.StepID]map[string]step.Ownership
	// declared and reported are never saved, so that what an earlier run
	// recorded cannot block this one. A key has one declarer, but can also be
	// reported by a step whose undeclared report conflicted with it.
	declared map[string]config.StepID
	reported map[config.StepID]map[string]bool
}

// loadOwnership reads the record at path. A missing, unreadable, corrupt, or
// other-version file yields an empty store.
func loadOwnership(ctx context.Context, path string) *ownershipStore {
	s := &ownershipStore{
		path:     path,
		logger:   log.Ctx(ctx),
		held:     map[config.StepID]map[string]step.Ownership{},
		declared: map[string]config.StepID{},
		reported: map[config.StepID]map[string]bool{},
	}

	b, err := os.ReadFile(path) //nolint:gosec // path is the project's own workspace file
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.logger.Warn("ignoring unreadable ownership record", "path", path, "error", err)
		}
		return s
	}
	if len(b) == 0 {
		return s
	}
	var file ownershipFile
	if err := json.Unmarshal(b, &file); err != nil {
		s.logger.Warn("ignoring corrupt ownership record", "path", path, "error", err)
		return s
	}
	if file.Version != ownershipVersion {
		s.logger.Warn("ignoring ownership record of another version", "path", path, "version", file.Version)
		return s
	}
	for _, rec := range file.Entries {
		scope, scopeOK := recordScope(rec.Scope)
		entry := step.Ownership{Key: rec.Key, Identity: rec.Identity, State: recordState(rec.State)}
		if !scopeOK || rec.Step == "" || !validOwnership(entry) {
			continue
		}
		s.put(config.StepID{Scope: scope, Name: rec.Step}, entry)
	}
	return s
}

func recordScope(name string) (config.Scope, bool) {
	for _, scope := range []config.Scope{config.ScopeSetup, config.ScopeEnv} {
		if scope.String() == name {
			return scope, true
		}
	}
	return 0, false
}

func recordState(name string) step.OwnershipState {
	switch name {
	case recordCreating:
		return step.OwnershipStateCreating
	case recordCreated:
		return step.OwnershipStateCreated
	default:
		return step.OwnershipStateUnspecified
	}
}

// validOwnership reports whether entry says enough to be recorded.
func validOwnership(entry step.Ownership) bool {
	return entry.Key != "" &&
		(entry.State == step.OwnershipStateCreating || entry.State == step.OwnershipStateCreated)
}

// isAbsence reports whether entry says that what its key names does not exist.
func isAbsence(entry step.Ownership) bool {
	return entry.Key != "" && entry.State == step.OwnershipStateAbsent
}

// put stores entry for id. The caller holds s.mu, or owns s alone.
func (s *ownershipStore) put(id config.StepID, entry step.Ownership) {
	if s.held[id] == nil {
		s.held[id] = map[string]step.Ownership{}
	}
	s.held[id][entry.Key] = normalizeOwnership(entry)
}

// normalizeOwnership returns entry with its identity sorted and without
// duplicates, so that two reports of one set compare equal.
func normalizeOwnership(entry step.Ownership) step.Ownership {
	if len(entry.Identity) == 0 {
		entry.Identity = nil
		return entry
	}
	entry.Identity = slices.Compact(slices.Sorted(slices.Values(entry.Identity)))
	return entry
}

// Declare registers the keys that id is about to hold, replacing what id
// declared before. It returns an error wrapping [ErrOwnershipConflict], and
// registers nothing, when another step declared or reported one of them in this
// session. The error names the first such key, and the entries of id under
// every such key are removed. A key that id already declared stays its own.
func (s *ownershipStore) Declare(id config.StepID, keys []string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var conflict error
	var discarded bool
	for _, key := range keys {
		other, taken := s.declared[key]
		if taken && other == id {
			continue
		}
		if !taken {
			other, taken = s.otherReporter(id, key)
		}
		if !taken {
			continue
		}
		discarded = s.discard(id, key) || discarded
		if conflict == nil {
			conflict = ownershipConflict(id, key, other)
		}
	}
	if discarded {
		s.save()
	}
	if conflict != nil {
		return conflict
	}
	maps.DeleteFunc(s.declared, func(_ string, owner config.StepID) bool { return owner == id })
	for _, key := range keys {
		s.declared[key] = id
	}
	return nil
}

func ownershipConflict(id config.StepID, key string, other config.StepID) error {
	return fmt.Errorf("%s: ownership key %q is already owned by %s: %w", id, key, other, ErrOwnershipConflict)
}

// otherReporter returns the first step other than id, in step order, that
// reported key in this session. The caller holds s.mu.
func (s *ownershipStore) otherReporter(id config.StepID, key string) (config.StepID, bool) {
	var owners []config.StepID
	for other, keys := range s.reported {
		if other != id && keys[key] {
			owners = append(owners, other)
		}
	}
	if len(owners) == 0 {
		return config.StepID{}, false
	}
	return slices.MinFunc(owners, config.CompareStepID), true
}

// Update records one entry that id reported, replacing its entry of the same
// key. An entry in state absent is never recorded: it removes the entry of id
// under its key, and cannot conflict, because it touches nothing that another
// step holds. An entry with no key or no state is ignored. It returns an error
// wrapping [ErrOwnershipConflict] when id did not declare the key and another
// step declared or reported it in this session. The entry is then not recorded,
// and the entry id had under the key is removed.
func (s *ownershipStore) Update(id config.StepID, entry step.Ownership) error {
	if s == nil {
		return nil
	}
	if isAbsence(entry) {
		s.Drop(id, entry.Key)
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !validOwnership(entry) {
		s.logger.Warn("ignoring incomplete ownership entry", "step", id.String(), "key", entry.Key)
		return nil
	}
	if err := s.admit(id, entry.Key); err != nil {
		if s.discard(id, entry.Key) {
			s.save()
		}
		return err
	}
	entry = normalizeOwnership(entry)
	if old, ok := s.held[id][entry.Key]; ok && equalOwnership(old, entry) {
		return nil
	}
	s.put(id, entry)
	s.save()
	return nil
}

// admit applies the conflict rule to a key that id reported. A key that id did
// not declare conflicts with another step's report or declaration. The caller
// holds s.mu.
func (s *ownershipStore) admit(id config.StepID, key string) error {
	var conflict error
	declarer, declared := s.declared[key]
	if !declared || declarer != id {
		if other, taken := s.otherReporter(id, key); taken {
			return ownershipConflict(id, key, other)
		}
		if declared {
			conflict = ownershipConflict(id, key, declarer)
		}
	}
	// A report refused against a declaration alone is still remembered, so that
	// it counts if the declarer releases the key: id may have acted on the
	// target. The next result of id replaces what is remembered.
	if s.reported[id] == nil {
		s.reported[id] = map[string]bool{}
	}
	s.reported[id][key] = true
	return conflict
}

// discard removes the entry of id under key from memory, and says whether
// there was one. The caller holds s.mu, and saves.
func (s *ownershipStore) discard(id config.StepID, key string) bool {
	if _, ok := s.held[id][key]; !ok {
		return false
	}
	delete(s.held[id], key)
	if len(s.held[id]) == 0 {
		delete(s.held, id)
	}
	return true
}

func equalOwnership(a, b step.Ownership) bool {
	return a.Key == b.Key && a.State == b.State && slices.Equal(a.Identity, b.Identity)
}

// Set replaces every entry of id with entries, so an entry that id no longer
// reports is dropped, and so is one that a later entry in state absent names.
// An entry with no key or no state is ignored. Each other entry
// is subject to the conflict rule of [ownershipStore.Update], and Set returns
// the first conflict.
func (s *ownershipStore) Set(id config.StepID, entries []step.Ownership) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.reported, id)
	var conflict error
	next := make(map[string]step.Ownership, len(entries))
	for _, entry := range entries {
		if isAbsence(entry) {
			delete(next, entry.Key)
			delete(s.reported[id], entry.Key)
			continue
		}
		if !validOwnership(entry) {
			s.logger.Warn("ignoring incomplete ownership entry", "step", id.String(), "key", entry.Key)
			continue
		}
		if err := s.admit(id, entry.Key); err != nil {
			if conflict == nil {
				conflict = err
			}
			continue
		}
		next[entry.Key] = normalizeOwnership(entry)
	}
	if maps.EqualFunc(s.held[id], next, equalOwnership) {
		return conflict
	}
	if len(next) == 0 {
		delete(s.held, id)
	} else {
		s.held[id] = next
	}
	s.save()
	return conflict
}

// Entries returns what id holds, ordered by key, or nil.
func (s *ownershipStore) Entries(id config.StepID) []step.Ownership {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return sortedOwnership(s.held[id])
}

func sortedOwnership(entries map[string]step.Ownership) []step.Ownership {
	if len(entries) == 0 {
		return nil
	}
	return slices.SortedFunc(maps.Values(entries), func(a, b step.Ownership) int {
		return strings.Compare(a.Key, b.Key)
	})
}

// Forget removes every entry, declaration, and report of id, for a step whose
// resources are gone.
func (s *ownershipStore) Forget(id config.StepID) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.declared, func(_ string, owner config.StepID) bool { return owner == id })
	delete(s.reported, id)
	if _, ok := s.held[id]; !ok {
		return
	}
	delete(s.held, id)
	s.save()
}

// Drop removes the entry and report of id under key, for a resource that is
// gone. The declaration of the key stays, because the step still targets it.
func (s *ownershipStore) Drop(id config.StepID, key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.reported[id], key)
	if s.discard(id, key) {
		s.save()
	}
}

// save writes the record. The caller holds s.mu.
func (s *ownershipStore) save() {
	file := ownershipFile{Version: ownershipVersion, Entries: []ownershipRecord{}}
	for _, id := range slices.SortedFunc(maps.Keys(s.held), config.CompareStepID) {
		for _, entry := range sortedOwnership(s.held[id]) {
			state := recordCreating
			if entry.State == step.OwnershipStateCreated {
				state = recordCreated
			}
			file.Entries = append(file.Entries, ownershipRecord{
				Scope: id.Scope.String(), Step: id.Name,
				Key: entry.Key, Identity: entry.Identity, State: state,
			})
		}
	}
	b, err := json.Marshal(file)
	if err == nil {
		err = replaceFile(s.path, b)
	}
	if err != nil {
		s.logger.Warn("save ownership record", "path", s.path, "error", err)
	}
}

// replaceFile replaces path with b. A crash leaves either the old content or
// the new one: the data is synced before the rename makes it visible.
func replaceFile(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("engine: create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("engine: create a temporary file in %s: %w", dir, err)
	}
	// After the rename there is nothing left to remove.
	defer func() { _ = os.Remove(tmp.Name()) }()

	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return fmt.Errorf("engine: write %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("engine: replace %s: %w", path, err)
	}
	return nil
}
