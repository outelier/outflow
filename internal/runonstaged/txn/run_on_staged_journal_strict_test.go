package txn

// Strict journal evidence coverage. These tests use the disposable real-Git
// recovery and post-commit fixtures so acceptance of a malformed journal is
// proven against the actual durable evidence rather than only a decoder call.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type strictJournalCase struct {
	name   string
	mutate func(t *testing.T, data []byte) []byte
}

func strictJournalCases() []strictJournalCase {
	return []strictJournalCase{
		{
			name: "removed_patches_field",
			mutate: func(t *testing.T, data []byte) []byte {
				return prependJournalMember(t, data, `"patches": []`)
			},
		},
		{
			name: "unknown_field",
			mutate: func(t *testing.T, data []byte) []byte {
				return prependJournalMember(t, data, `"future_field": true`)
			},
		},
		{
			name: "duplicate_field_name",
			mutate: func(t *testing.T, data []byte) []byte {
				return prependJournalMember(t, data, `"schema_version": 1`)
			},
		},
		{
			name: "duplicate_map_name",
			mutate: func(t *testing.T, data []byte) []byte {
				return duplicateJournalName(t, data, "a.txt")
			},
		},
		{
			name: "noncanonical_field_name",
			mutate: func(t *testing.T, data []byte) []byte {
				return renameJournalField(t, data, "phase", "Phase")
			},
		},
	}
}

func prependJournalMember(t *testing.T, data []byte, member string) []byte {
	t.Helper()
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		t.Fatalf("journal fixture is not a JSON object: %q", data)
	}
	result := make([]byte, 0, len(trimmed)+len(member)+3)
	result = append(result, '{')
	result = append(result, member...)
	result = append(result, ',', '\n')
	result = append(result, trimmed[1:]...)
	return result
}

func duplicateJournalName(t *testing.T, data []byte, name string) []byte {
	t.Helper()
	needle := []byte(`"` + name + `":`)
	index := bytes.Index(data, needle)
	if index < 0 {
		t.Fatalf("journal fixture lacks map member %q: %s", name, data)
	}
	insertion := []byte(`"` + name + `": "duplicate", `)
	result := make([]byte, 0, len(data)+len(insertion))
	result = append(result, data[:index]...)
	result = append(result, insertion...)
	result = append(result, data[index:]...)
	return result
}

func renameJournalField(t *testing.T, data []byte, from, to string) []byte {
	t.Helper()
	needle := []byte(`"` + from + `"`)
	if !bytes.Contains(data, needle) {
		t.Fatalf("journal fixture lacks field %q: %s", from, data)
	}
	return bytes.Replace(data, needle, []byte(`"`+to+`"`), 1)
}

func TestRecoverRejectsMissingPermissionCheckpoint(t *testing.T) {
	parallelLeaseTest(t)
	ctx := context.Background()

	t.Run("prepared_original", func(t *testing.T) {
		root, repo, tx := prepareRecoveryGuardFixture(t)
		mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
			j.Original.Perms = nil
		})
		journalBefore := fileBytes(t, tx.journalPath)
		indexBefore := fileBytes(t, repo.IndexPath)

		got, err := Recover(ctx, repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "permissions") {
			t.Fatalf("missing original permissions = %+v, %v; want recovery required", got, err)
		}
		requireRecoveryGuardPreserved(t, tx.journalPath, tx.backupPath, repo.IndexPath, journalBefore, indexBefore, filepath.Join(root, "a.txt"), "staged\n")
		if _, statErr := os.Lstat(tx.Dir); statErr != nil {
			t.Fatalf("permission refusal removed the transaction directory: %v", statErr)
		}
	})

	t.Run("verified_checkpoint", func(t *testing.T) {
		root, repo, tx := interruptedRestage(t)
		mutateRecoveryGuardJournal(t, tx.journalPath, func(j *Journal) {
			j.Verified.Perms = nil
		})
		journalBefore := fileBytes(t, tx.journalPath)
		indexBefore := fileBytes(t, repo.IndexPath)

		got, err := Recover(ctx, repo, false)
		if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" || !strings.Contains(err.Error(), "permissions") {
			t.Fatalf("missing verified permissions = %+v, %v; want recovery required", got, err)
		}
		requireRecoveryGuardPreserved(t, tx.journalPath, tx.backupPath, repo.IndexPath, journalBefore, indexBefore, filepath.Join(root, "a.txt"), "formatted\n")
		if _, statErr := os.Lstat(tx.Dir); statErr != nil {
			t.Fatalf("permission refusal removed the transaction directory: %v", statErr)
		}
	})
}

func TestRecoverRejectsNonStrictJournalEncoding(t *testing.T) {
	parallelLeaseTest(t)
	ctx := context.Background()

	for _, tc := range strictJournalCases() {
		t.Run(tc.name, func(t *testing.T) {
			root, repo, tx := prepareRecoveryGuardFixture(t)
			data := tc.mutate(t, fileBytes(t, tx.journalPath))
			if err := os.WriteFile(tx.journalPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			journalBefore := fileBytes(t, tx.journalPath)
			indexBefore := fileBytes(t, repo.IndexPath)

			got, err := Recover(ctx, repo, false)
			if !errors.Is(err, ErrRecoveryRequired) || got.State != "required" {
				t.Fatalf("malformed journal recovery = %+v, %v; want recovery required", got, err)
			}
			if !strings.Contains(err.Error(), "invalid journal") {
				t.Fatalf("malformed journal error = %v, want invalid journal refusal", err)
			}
			requireRecoveryGuardPreserved(t, tx.journalPath, tx.backupPath, repo.IndexPath, journalBefore, indexBefore, filepath.Join(root, "a.txt"), "staged\n")
			if _, statErr := os.Lstat(tx.Dir); statErr != nil {
				t.Fatalf("malformed journal refusal removed the transaction directory: %v", statErr)
			}
		})
	}
}

func TestRecoverRetainsPermissionlessPreparedWindow(t *testing.T) {
	parallelLeaseTest(t)
	_, repo := testRepo(t)
	tx, err := Begin(context.Background(), repo, "strict-empty-prepared")
	if err != nil {
		t.Fatal(err)
	}
	data := fileBytes(t, tx.journalPath)
	if bytes.Contains(data, []byte(`"perms"`)) {
		t.Fatalf("initial prepared journal unexpectedly recorded permissions: %s", data)
	}
	journal := mustReadJournal(t, tx.journalPath)
	if journal.Phase != PhasePrepared || len(journal.Files) != 0 || journal.Original.Perms != nil {
		t.Fatalf("initial prepared journal = %+v, want empty matched set without permissions", journal)
	}
	if err := tx.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tx.backupPath); err != nil {
		t.Fatal(err)
	}

	got, err := Recover(context.Background(), repo, false)
	if err != nil || got.State != "restored" || got.Journal != tx.journalPath {
		t.Fatalf("initial prepared recovery = %+v, %v; want restored", got, err)
	}
	if _, statErr := os.Lstat(tx.journalPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("initial prepared recovery kept the journal: %v", statErr)
	}
	if _, statErr := os.Lstat(tx.Dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("initial prepared recovery kept the transaction directory: %v", statErr)
	}
}

func TestPostCommitRejectsNonStrictJournalEncoding(t *testing.T) {
	t.Parallel()
	for _, tc := range strictJournalCases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newPostCommitFixture(t)
			data := tc.mutate(t, fileBytes(t, f.JournalPath))
			writePostCommitGuardJournal(t, f, data)
			index := fileBytes(t, f.Destination)
			journal := fileBytes(t, f.JournalPath)

			err := PostCommit(context.Background(), f.Repo, ".git/index", postCommitAllow)
			requirePostCommitError(t, err, "read post-commit journal", "invalid journal")

			requirePostCommitGuardPreserved(t, f, index, journal)
		})
	}
}
