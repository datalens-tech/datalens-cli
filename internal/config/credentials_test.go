package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zalando/go-keyring"
)

func init() { keyring.MockInit() }

func browserStore(t *testing.T) Store {
	t.Helper()
	s := testStore(t)
	if err := s.Create(t.Context(), "work", Profile{Installation: "cloud"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func testKey() ([]byte, error) { return []byte("private-key-secret"), nil }

func TestSharedKeyInitialization(t *testing.T) {
	s := browserStore(t)
	var calls atomic.Int32
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			key, file, err := s.EnsureDPoPKey(t.Context(), func() ([]byte, error) {
				calls.Add(1)
				return testKey()
			})
			if err != nil || file || string(key) != "private-key-secret" {
				t.Errorf("unexpected key initialization: file=%v err=%v", file, err)
			}
		})
	}
	group.Wait()
	if calls.Load() != 1 {
		t.Fatal("generated more than one key")
	}
	other := browserStore(t)
	data, _, err := other.EnsureDPoPKey(t.Context(), func() ([]byte, error) { return []byte("other"), nil })
	if err != nil || string(data) != "other" {
		t.Fatal("key shared across configuration directories")
	}
	if err := s.Create(t.Context(), "manual", Profile{Installation: "cloud", AuthType: AuthManual}); err != nil {
		t.Fatal(err)
	}
	keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
	t.Cleanup(keyring.MockInit)
	if _, err := s.Delete(t.Context(), "manual", nil); err != nil {
		t.Fatal("manual profiles should not need keyring access")
	}
	_, _, err = s.EnsureDPoPKey(t.Context(), testKey)
	requireCode(t, err, "CONFIG_IO")
	doc, err := s.Load()
	if err != nil || doc.CredentialStorage != storageKeyring {
		t.Fatal("lost the original keyring selection")
	}
}

func TestKeyringErrorsDoNotSelectFileStorage(t *testing.T) {
	t.Cleanup(keyring.MockInit)
	for _, cause := range []error{os.ErrPermission, errors.New("locked secret"), keyring.ErrSetDataTooBig} {
		keyring.MockInitWithError(cause)
		s := browserStore(t)
		_, _, err := s.EnsureDPoPKey(t.Context(), testKey)
		requireCode(t, err, "CONFIG_IO")
		if strings.Contains(err.Error(), "secret") {
			t.Fatal("exposed provider diagnostics")
		}
		doc, err := s.Load()
		if err != nil || doc.CredentialStorage != "" {
			t.Fatal("unexpected fallback")
		}
	}
}

func TestEncryptedFallback(t *testing.T) {
	keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
	t.Cleanup(keyring.MockInit)
	s := browserStore(t)
	ctx := t.Context()
	old := s.legacySessionPath("work")
	if err := os.WriteFile(old, []byte("unsafe"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := s.ReadSession("work"); err != nil || data != nil {
		t.Fatal("accepted a legacy plaintext session")
	}
	key, file, err := s.EnsureDPoPKey(ctx, testKey)
	if err != nil || !file {
		t.Fatalf("no encrypted fallback: %v", err)
	}
	keyring.MockInit()
	doc, err := s.Load()
	if err != nil || doc.CredentialStorage != storageFile {
		t.Fatal("did not persist file storage")
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal("removed the old session before sign-in")
	}
	session := []byte("access-and-refresh-secret")
	save := func(Profile) ([]byte, error) { return session, nil }
	if err := s.UpdateSession(ctx, "work", save); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("left plaintext session on disk")
	}
	read := func(account string) []byte {
		t.Helper()
		path := filepath.Join(s.Dir, account+".enc")
		if info, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatal("missing or unsafe credential file")
		}
		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, key) || bytes.Contains(data, session) {
			t.Fatal("expected encrypted credentials")
		}
		return data
	}
	keyFile := read(dpopAccount)
	account := sessionAccount("work")
	first := read(account)
	if err := s.UpdateSession(ctx, "work", save); err != nil || bytes.Equal(first, read(account)) {
		t.Fatal("expected a fresh nonce per write")
	}
	if data, err := s.ReadSession("work"); err != nil || !bytes.Equal(data, session) {
		t.Fatal("failed to restore the encrypted session")
	}
	path := filepath.Join(s.Dir, account+".enc")
	first[0] ^= 1
	for _, invalid := range [][]byte{first, keyFile} {
		if err := os.WriteFile(path, invalid, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := s.ReadSession("work")
		requireCode(t, err, "CONFIG_IO")
	}
	if _, err := s.Delete(ctx, "work", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleting the profile left an encrypted session")
	}
	if got, err := s.ReadDPoPKey(); err != nil || !bytes.Equal(got, key) {
		t.Fatal("deleting the profile removed the shared key")
	}
}

func TestSaveLoginChecksOriginalProfile(t *testing.T) {
	s := browserStore(t)
	ctx := t.Context()
	if _, _, err := s.EnsureDPoPKey(ctx, testKey); err != nil {
		t.Fatal(err)
	}
	doc, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	original := doc.Profiles["work"].Profile
	if err := s.SaveLogin(ctx, "work", original, "first", []byte("first-session")); err != nil {
		t.Fatal(err)
	}
	// A second browser started before the first sign-in finished.
	requireCode(t, s.SaveLogin(ctx, "work", original, "second", []byte("second-session")), "PROFILE_CHANGED")
	if got, err := s.ReadSession("work"); err != nil || string(got) != "first-session" {
		t.Fatal("late sign-in replaced the first session")
	}
	if got, err := s.Load(); err != nil || got.Profiles["work"].SubjectID != "first" {
		t.Fatal("late sign-in replaced the account")
	}
}
