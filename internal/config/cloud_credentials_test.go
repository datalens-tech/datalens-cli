package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"uuid"

	"github.com/zalando/go-keyring"
)

func init() { keyring.MockInit() }

func oauthStore(t *testing.T) Store {
	t.Helper()
	store := testStore(t)
	if err := store.Create(t.Context(), "work", Profile{Installation: "cloud"}); err != nil {
		t.Fatal(err)
	}
	return store
}

func testBinding(subject string) ProfileState {
	return ProfileState{ProfileID: uuid.New(), SubjectID: subject}
}

func testKey() ([]byte, error) { return []byte("private-key-secret"), nil }

func TestConcurrentDPoPKeyInitialization(t *testing.T) {
	store := oauthStore(t)
	ctx := t.Context()
	key, err := store.EnsureDPoPKey(ctx, false, func() ([]byte, error) {
		// Start a second sign-in while the first key is still being generated.
		_, err := store.EnsureDPoPKey(ctx, false, func() ([]byte, error) {
			t.Fatal("second sign-in started generating another key")
			return nil, nil
		})
		requireCode(t, err, "CONFIG_LOCKED")
		return testKey()
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(store.Dir, ".config.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	saved, err := store.EnsureDPoPKey(ctx, false, testKey)
	if err != nil || !bytes.Equal(saved, key) {
		t.Fatalf("expected to reuse the key while config is locked: %v", err)
	}
}

func TestSharedKeyInitialization(t *testing.T) {
	store := oauthStore(t)
	key, err := store.EnsureDPoPKey(t.Context(), false, testKey)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.EnsureDPoPKey(t.Context(), false, func() ([]byte, error) {
		t.Fatal("regenerated the shared key")
		return nil, nil
	})
	if err != nil || !bytes.Equal(saved, key) {
		t.Fatalf("failed to reuse the shared key: %v", err)
	}

	otherStore := oauthStore(t)
	data, err := otherStore.EnsureDPoPKey(t.Context(), false, func() ([]byte, error) { return []byte("other"), nil })
	if err != nil || string(data) != "other" {
		t.Fatal("key shared across configuration directories")
	}

	if err := store.Create(t.Context(), "static-token", Profile{Installation: "cloud", AuthType: AuthStaticToken}); err != nil {
		t.Fatal(err)
	}
	keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
	t.Cleanup(keyring.MockInit)
	if _, err := store.Delete(t.Context(), "static-token", nil); err != nil {
		t.Fatal("static-token profiles should not need keyring access")
	}

	_, err = store.EnsureDPoPKey(t.Context(), false, testKey)
	requireCode(t, err, "CONFIG_IO")
	doc, err := store.Load()
	if err != nil || doc.CredentialStorage != storageKeyring {
		t.Fatal("lost the original keyring selection")
	}
}

func TestKeyringErrorsDoNotSelectFileStorage(t *testing.T) {
	t.Cleanup(keyring.MockInit)
	for _, cause := range []error{os.ErrPermission, errors.New("locked secret"), keyring.ErrSetDataTooBig} {
		keyring.MockInitWithError(cause)
		store := oauthStore(t)
		_, err := store.EnsureDPoPKey(t.Context(), true, testKey)
		requireCode(t, err, "CONFIG_IO")
		if strings.Contains(err.Error(), "secret") {
			t.Fatal("exposed provider diagnostics")
		}
		doc, err := store.Load()
		if err != nil || doc.CredentialStorage != "" {
			t.Fatal("unexpected fallback")
		}
	}
}

func TestEncryptedFallback(t *testing.T) {
	keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
	t.Cleanup(keyring.MockInit)
	store := oauthStore(t)
	ctx := t.Context()
	key, err := store.EnsureDPoPKey(ctx, true, testKey)
	if err != nil {
		t.Fatalf("no encrypted fallback: %v", err)
	}

	keyring.MockInit()
	doc, err := store.Load()
	if err != nil || doc.CredentialStorage != storageFile {
		t.Fatal("did not persist file storage")
	}

	session := []byte("access-and-refresh-secret")
	profile := doc.Profiles["work"].Profile
	binding := testBinding("user")
	if err := store.SaveSession(ctx, "work", profile, binding, session); err != nil {
		t.Fatal(err)
	}

	read := func(account string) []byte {
		t.Helper()
		path := store.credentials(doc.State).path(account)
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
	account := sessionAccount(binding.ProfileID)
	first := read(account)
	profile.ProfileState = binding
	if err := store.SaveSession(ctx, "work", profile, binding, session); err != nil || bytes.Equal(first, read(account)) {
		t.Fatal("expected a fresh nonce per write")
	}
	if data, err := store.ReadSession("work"); err != nil || !bytes.Equal(data, session) {
		t.Fatal("failed to restore the encrypted session")
	}

	path := store.credentials(doc.State).path(account)
	first[0] ^= 1
	for _, invalid := range [][]byte{first, keyFile} {
		if err := os.WriteFile(path, invalid, 0600); err != nil {
			t.Fatal(err)
		}
		_, err := store.ReadSession("work")
		requireCode(t, err, "CONFIG_IO")
	}

	if _, err := store.Delete(ctx, "work", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleting the profile left an encrypted session")
	}
	if got, err := store.ReadDPoPKey(); err != nil || !bytes.Equal(got, key) {
		t.Fatal("deleting the profile removed the shared key")
	}
}

func TestDeleteInvalidOAuthProfileRemovesSession(t *testing.T) {
	store := oauthStore(t)
	ctx := t.Context()
	if _, err := store.EnsureDPoPKey(ctx, false, testKey); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(ctx, "work", doc.Profiles["work"].Profile, testBinding("user"), []byte("session")); err != nil {
		t.Fatal(err)
	}

	if err := store.mutateProfiles(ctx, func(doc *Document) error {
		entry := doc.Profiles["work"]
		entry.APIEndpoint = "http://example.com"
		doc.Profiles["work"] = entry
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	doc, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = Resolve(doc, "work", "")
	requireCode(t, err, "CONFIG_INVALID")

	profile := doc.Profiles["work"]
	if _, err := store.Delete(ctx, "work", &profile); err != nil {
		t.Fatal(err)
	}
	if data, err := store.credentials(doc.State).read(sessionAccount(profile.ProfileID)); err != nil || data != nil {
		t.Fatalf("expected no session after profile deletion, got %d bytes, err=%v", len(data), err)
	}
}

func TestSaveSessionChecksOriginalProfile(t *testing.T) {
	store := oauthStore(t)
	ctx := t.Context()
	if _, err := store.EnsureDPoPKey(ctx, false, testKey); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	original := doc.Profiles["work"].Profile
	if err := store.SaveSession(ctx, "work", original, testBinding("first"), []byte("first-session")); err != nil {
		t.Fatal(err)
	}

	// A second browser started before the first sign-in finished.
	requireCode(t, store.SaveSession(ctx, "work", original, testBinding("second"), []byte("second-session")), "PROFILE_CHANGED")
	if got, err := store.ReadSession("work"); err != nil || string(got) != "first-session" {
		t.Fatal("late sign-in replaced the first session")
	}
	if got, err := store.Load(); err != nil || got.Profiles["work"].SubjectID != "first" {
		t.Fatal("late sign-in replaced the account")
	}
}
