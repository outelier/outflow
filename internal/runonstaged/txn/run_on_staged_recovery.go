package txn

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/outelier/core/gitx"
)

// RecoveryResult describes the result, or the would-be result of a dry run.
// Required includes refusals that deliberately preserve all transaction evidence.
// Produced reports that recovery admitted the evidence and produced a state;
// admission failures before a state exists leave it false.
type RecoveryResult struct {
	SchemaVersion int    `json:"schema_version"`
	State         string `json:"state"`
	Journal       string `json:"journal"`
	Produced      bool   `json:"-"`
}

// Recover considers only durable evidence. It does not load configuration or
// rerun tasks. A dry run never opens the lease or writes any state.
func Recover(ctx context.Context, repo gitx.Repository, dryRun bool) (RecoveryResult, error) {
	result := RecoveryResult{SchemaVersion: JournalSchemaVersion, State: "required"}
	t, err := locateJournalTransaction(ctx, repo)
	if err != nil {
		return result, fmt.Errorf("%w: inspect recovery state: %w", ErrRecoveryRequired, err)
	}
	if t == nil {
		result.State = "none"
		result.Produced = true
		return result, nil
	}
	result.Journal = t.journalPath
	if !dryRun {
		if err := t.acquireJournalLease(); err != nil {
			return result, err
		}
		defer func() { _ = t.Close() }()
	}
	journal, err := readJournal(t.journalPath)
	if err != nil {
		return result, fmt.Errorf("%w: read journal %s: %w", ErrRecoveryRequired, t.journalPath, err)
	}
	if err := t.admitJournal(journal); err != nil {
		return result, err
	}
	result.Produced = true
	state, err := t.recoverJournal(ctx, journal, dryRun)
	if err != nil {
		return result, fmt.Errorf("%w: preserved journal at %s: %w", ErrRecoveryRequired, t.journalPath, err)
	}
	result.State = state
	return result, nil
}

func (t *Transaction) recoverJournal(ctx context.Context, journal Journal, dryRun bool) (string, error) {
	switch journal.Phase {
	case PhaseCommitted:
		return "committed", t.recoveryCleanup(dryRun)
	case PhaseAwaitingPostCommit:
		if journal.PostCommitIndex == "" && journal.PostCommitHead == "" {
			return "restored", t.recoverAbortedCommit(ctx, journal, dryRun)
		}
		return "committed", t.recoverPostCommit(ctx, journal, dryRun)
	}
	if err := t.recoverEffectiveIndex(ctx, journal, dryRun); err != nil {
		return "", err
	}
	return "restored", nil
}

func (t *Transaction) recoveryCleanup(dryRun bool) error {
	if dryRun {
		return nil
	}
	return t.cleanup()
}

func (t *Transaction) recoverPostCommit(ctx context.Context, journal Journal, dryRun bool) error {
	if !filepath.IsAbs(journal.PostCommitIndex) || journal.PostCommitIndex != filepath.Clean(journal.PostCommitIndex) {
		return recoveryf("no usable recorded post-commit index; inspect HEAD and the transaction evidence without guessing a destination")
	}
	if !journal.ParentPrepared || journal.IndexRole != IndexTemporaryCommit || !temporaryCommitPath(*t.Repo, journal.Original.IndexPath) || validateIndexOID(journal.PostCommitHead) != nil {
		return recoveryf("journal does not prove an owned post-commit destination and HEAD")
	}
	if _, err := resolvePostCommitIndex(*t.Repo, journal.PostCommitIndex); err != nil {
		return err
	}
	t.Original = journal.Original
	if err := t.verifyIndexBackup(); err != nil {
		return err
	}
	if !dryRun {
		return t.finishPostCommit(ctx, journal)
	}
	compare, err := t.postCommitComparison(ctx, journal)
	if err != nil {
		return err
	}
	_, err = compare(ctx)
	return err
}

func (t *Transaction) recoverEffectiveIndex(ctx context.Context, journal Journal, dryRun bool) error {
	if journal.IndexRole != IndexReal && journal.IndexRole != IndexAlternateStandalone {
		return recoveryf("interrupted commit index is not a standalone recovery target; finish or abort the Git commit and inspect the journal")
	}
	t.Original = journal.Original
	t.IndexPath = t.Original.IndexPath
	if !filepath.IsAbs(t.IndexPath) || t.IndexPath != filepath.Clean(t.IndexPath) || IsLockPath(t.IndexPath) {
		return recoveryf("unsafe recorded effective index %q", t.IndexPath)
	}
	paths, err := validateMatched(journal.Files)
	if err != nil || !slices.Equal(paths, journal.Files) {
		return recoveryf("invalid matched paths in recovery journal: %v", err)
	}
	t.matched = paths
	if journal.Phase == PhasePrepared {
		if err := t.checkProtected(ctx, t.Original); err != nil {
			return err
		}
		if err := t.verifyMatchedWorktree(ctx, t.Original); err != nil {
			return err
		}
		// Begin publishes the initial journal before writing the optional empty
		// index backup; no mutations can have happened at that checkpoint.
		if _, err := os.Lstat(t.backupPath); len(paths) != 0 || !errors.Is(err, os.ErrNotExist) {
			if err := t.verifyIndexBackup(); err != nil {
				return err
			}
		}
		return t.recoveryCleanup(dryRun)
	}
	if journal.Verified == nil || len(paths) == 0 {
		return recoveryf("journal is missing the last verified checkpoint or matched paths")
	}
	t.Verified = *journal.Verified
	if t.Verified.IndexPath != t.IndexPath || t.Verified.Head != t.Original.Head ||
		t.Verified.Branch != t.Original.Branch || !equalMaps(t.Verified.Merge, t.Original.Merge) {
		return recoveryf("verified checkpoint does not describe the original repository state")
	}
	if err := t.validateVerifiedRecoveryCheckpoint(t.matched); err != nil {
		return err
	}

	if err := t.checkIndexState(); err != nil {
		return err
	}
	if err := t.verifyIndexBackup(); err != nil {
		return err
	}
	if err := t.verifyOriginalWorktreeObjects(ctx); err != nil {
		return err
	}
	compare, err := t.rollbackComparison(ctx)
	if err != nil {
		return err
	}
	changes, err := compare(ctx)
	if err != nil || dryRun {
		return err
	}
	return t.restoreWithJournal(ctx, journal, compare, len(changes) != 0)
}

var validCheckpointModes = map[string]struct{}{
	"100644": {},
	"100755": {},
}

// validateVerifiedRecoveryCheckpoint enforces the complete verified checkpoint
// shape before recovery may compare or replace its worktree evidence. Every
// matched path must have recorded worktree, mode, permission, and index
// evidence, the checkpoint must not carry evidence outside the matched set, and
// permissions and object IDs must be well formed.
func (t *Transaction) validateVerifiedRecoveryCheckpoint(paths []string) error {
	cp := t.Verified
	for _, path := range paths {
		worktree, ok := cp.Worktree[path]
		if !ok {
			return recoveryf("verified checkpoint is missing the worktree entry for %q", path)
		}
		if worktree != "" {
			if err := validateIndexOID(worktree); err != nil {
				return recoveryf("verified checkpoint worktree entry for %q is invalid: %v", path, err)
			}
		}
		mode, ok := cp.Modes[path]
		if !ok {
			return recoveryf("verified checkpoint is missing the mode entry for %q", path)
		}
		if worktree == "" {
			if mode != "" {
				return recoveryf("verified checkpoint mode for %q is inconsistent with a deleted path", path)
			}
		} else if _, valid := validCheckpointModes[mode]; !valid {
			return recoveryf("verified checkpoint mode for %q is invalid: %q", path, mode)
		}
		perm, ok := cp.Perms[path]
		if !ok || worktree != "" && perm == "" {
			return recoveryf("no recorded permission for %q in verified checkpoint permissions", path)
		}
		if worktree == "" {
			if perm != "" {
				return recoveryf("verified checkpoint permission for %q is inconsistent with a deleted path", path)
			}
		} else if _, err := decodePerm(perm); err != nil {
			return recoveryf("invalid recorded permission %q for %q: %v", perm, path, err)
		}
		oid, ok := cp.OIDs[path]
		if !ok {
			return recoveryf("last verified index entry for %q is not proven", path)
		}
		if oid != "" {
			if err := validateIndexOID(oid); err != nil {
				return recoveryf("last verified index entry for %q is not proven: %v", path, err)
			}
		}
	}
	if len(cp.Worktree) != len(paths) {
		return recoveryf("verified checkpoint contains worktree evidence outside the matched paths")
	}
	if len(cp.Modes) != len(paths) {
		return recoveryf("verified checkpoint contains mode evidence outside the matched paths")
	}
	if len(cp.Perms) != len(paths) {
		return recoveryf("verified checkpoint contains permission evidence outside the matched paths")
	}
	if len(cp.OIDs) != len(paths) {
		return recoveryf("verified checkpoint contains index evidence outside the matched paths")
	}
	return nil
}

func (t *Transaction) rollbackComparison(ctx context.Context) (func(context.Context) ([]IndexEntry, error), error) {
	backup := Transaction{Repo: t.Repo, Root: t.Root, IndexPath: t.backupPath}
	original, err := backup.matchedIndexEntries(ctx, t.matched)
	if err != nil {
		return nil, err
	}
	if len(original) != len(t.matched) {
		return nil, recoveryf("index backup does not contain every original matched path")
	}
	for path, entry := range original {
		if entry.OID != t.Original.OIDs[path] {
			return nil, recoveryf("index backup and journal disagree for %q", path)
		}
		if _, err := permFor(t.Original.Perms, path); err != nil {
			return nil, err
		}
	}
	return func(ctx context.Context) ([]IndexEntry, error) {
		if err := t.compareProtected(ctx, t.Verified); err != nil {
			return nil, err
		}
		if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
			if originalErr := t.verifyOriginalRecoveryState(ctx, original); originalErr != nil {
				return nil, originalErr
			}
			t.Verified.Worktree = cloneMap(t.Original.Worktree)
			t.Verified.Modes = cloneMap(t.Original.Modes)
			t.Verified.Perms = cloneMap(t.Original.Perms)
		}
		observed, err := t.matchedIndexEntries(ctx, t.matched)
		if err != nil {
			return nil, err
		}
		for _, path := range t.matched {
			if observed[path].OID != t.Verified.OIDs[path] {
				return nil, recoveryf("last verified index entry for %q is not proven", path)
			}
		}
		return t.reconciliationChanges(ctx, t.matched, observed, original)
	}, nil
}

// verifyOriginalRecoveryState independently proves that recovery already
// restored the exact recorded original state. The caller has validated the
// backup digest and original objects, and compareProtected already compared the
// protected Git state with the verified checkpoint, which the journal proves
// matches the original. This proof verifies the matched worktree, re-reads the
// matched entries, and checks that all unrelated entries still match the backup;
// it relies on neither the intended checkpoint nor the recovered index digest.
func (t *Transaction) verifyOriginalRecoveryState(ctx context.Context, original map[string]IndexEntry) error {
	if err := t.verifyMatchedWorktree(ctx, t.Original); err != nil {
		return err
	}
	observed, err := t.matchedIndexEntries(ctx, t.matched)
	if err != nil {
		return recoveryf("inspect recovered matched index entries: %v", err)
	}
	if !maps.Equal(original, observed) {
		return recoveryf("recovered index does not match the original staged entries")
	}
	return t.verifyUnrelatedIndex(ctx)
}

func (t *Transaction) restoreWithJournal(ctx context.Context, journal Journal, compare func(context.Context) ([]IndexEntry, error), changeIndex bool) error {
	journal.Phase, journal.Intended = PhaseRestoring, &t.Original
	if err := persistJournal(t.journalPath, journal); err != nil {
		return err
	}
	if changeIndex {
		if err := t.compareAndUpdateIndex(ctx, compare); err != nil {
			return err
		}
		if err := t.observeRecoveredIndex(ctx); err != nil {
			return err
		}
		journal.Verified = &t.Verified
		if err := persistJournal(t.journalPath, journal); err != nil {
			return err
		}
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Verified); err != nil {
		return err
	}
	if err := t.restoreOriginalWorktree(ctx); err != nil {
		return err
	}
	if err := t.verifyMatchedWorktree(ctx, t.Original); err != nil {
		return err
	}
	if err := t.checkProtected(ctx, t.Verified); err != nil {
		return err
	}
	journal.Phase = PhaseCommitted
	if err := persistJournal(t.journalPath, journal); err != nil {
		return err
	}
	return t.cleanup()
}

func (t *Transaction) observeRecoveredIndex(ctx context.Context) error {
	digest, err := hashFile(t.IndexPath)
	if err != nil {
		return err
	}
	backup := Transaction{Repo: t.Repo, Root: t.Root, IndexPath: t.backupPath}
	original, err := backup.matchedIndexEntries(ctx, t.matched)
	if err != nil {
		return err
	}
	observed, err := t.matchedIndexEntries(ctx, t.matched)
	if err != nil {
		return err
	}
	if !maps.Equal(original, observed) {
		return recoveryf("recovered index does not match the original staged entries")
	}
	if err := t.verifyUnrelatedIndex(ctx); err != nil {
		return err
	}
	verified := cloneCheckpoint(t.Verified)
	verified.IndexSHA256, verified.OIDs = digest, cloneMap(t.Original.OIDs)
	if err := t.checkProtected(ctx, verified); err != nil {
		return err
	}
	t.Verified = verified
	return nil
}
