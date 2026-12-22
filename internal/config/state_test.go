package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/zalando/go-keyring"
)

func TestLocalCredentialIdentity(t *testing.T) {
	for _, storage := range []string{storageKeyring, storageFile} {
		t.Run(storage, func(t *testing.T) {
			ctx := t.Context()
			store := oauthStore(t)
			if storage == storageFile {
				keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
				t.Cleanup(keyring.MockInit)
			}
			if _, err := store.EnsureDPoPKey(ctx, true, testKey); err != nil {
				t.Fatal(err)
			}
			doc, err := store.Load()
			if err != nil || doc.CredentialStoreID == uuid.Nil() || doc.CredentialStorage != storage || len(doc.Bindings) != 0 {
				t.Fatalf("unexpected state before sign-in: %+v, %v", doc.State, err)
			}
			binding := testBinding("alice")
			if err := store.SaveSession(ctx, "work", doc.Profiles["work"].Profile, binding, []byte("session-secret")); err != nil {
				t.Fatal(err)
			}
			if storage == storageKeyring {
				service := "datalens-cli-" + doc.CredentialStoreID.String()
				for account, want := range map[string]string{"dpop-key": "private-key-secret", "session-" + binding.ProfileID.String(): "session-secret"} {
					if got, err := keyring.Get(service, account); err != nil || got != want {
						t.Fatalf("missing keyring account %s: %v", account, err)
					}
				}
			}

			moved := Store{Dir: store.Dir + "-moved"}
			if err := os.Rename(store.Dir, moved.Dir); err != nil {
				t.Fatal(err)
			}
			if got, err := moved.ReadSession("work"); err != nil || string(got) != "session-secret" {
				t.Fatalf("lost session after move: %v", err)
			}
			if got, err := moved.ReadDPoPKey(); err != nil || string(got) != "private-key-secret" {
				t.Fatalf("lost key after move: %v", err)
			}
			data, err := os.ReadFile(filepath.Join(moved.Dir, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			state, err := os.ReadFile(filepath.Join(moved.Dir, "state.json"))
			if err != nil || bytes.Contains(state, []byte("secret")) || !bytes.Contains(state, []byte("alice")) {
				t.Fatalf("unexpected local state: %v", err)
			}
			if err := os.Mkdir(store.Dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(store.Dir, "config.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			fresh, err := store.Load()
			if err != nil || fresh.ActiveName() != "work" || fresh.CredentialStorage != "" || fresh.CredentialStoreID != uuid.Nil() || fresh.Profiles["work"].SubjectID != "" {
				t.Fatalf("copied local state with config: %+v, %v", fresh.State, err)
			}
			keyring.MockInit()
			if _, err := store.EnsureDPoPKey(ctx, false, testKey); err != nil {
				t.Fatal(err)
			}
			fresh, err = store.Load()
			if err != nil || fresh.CredentialStoreID == doc.CredentialStoreID || fresh.CredentialStorage != storageKeyring {
				t.Fatalf("expected an independent keyring: %+v, %v", fresh.State, err)
			}
		})
	}
}

func TestProfileBindingFollowsLocalName(t *testing.T) {
	ctx := t.Context()
	store := oauthStore(t)
	if _, err := store.EnsureDPoPKey(ctx, false, testKey); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	binding := testBinding("alice")
	if err := store.SaveSession(ctx, "work", doc.Profiles["work"].Profile, binding, []byte("session")); err != nil {
		t.Fatal(err)
	}

	// Simulate an external config edit. The original account stays local.
	path := filepath.Join(store.Dir, "config.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte(`"work"`), []byte(`"new"`), 1)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.Use(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	doc, err = store.Load()
	if err != nil || doc.Bindings["work"] != binding || doc.Profiles["new"].ProfileID != uuid.Nil() {
		t.Fatalf("unexpected binding after external edit: %+v, %v", doc.State, err)
	}
	if data, err := store.ReadSession("new"); err != nil || data != nil {
		t.Fatalf("reused old session under a new name: %v", err)
	}
	if err := store.mutateState(ctx, func(doc *Document) error {
		doc.Bindings["new"] = doc.Bindings["work"]
		delete(doc.Bindings, "work")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if data, err := store.ReadSession("new"); err != nil || string(data) != "session" {
		t.Fatalf("lost session with preserved UUID: %v", err)
	}
	if err := store.DeleteSession(ctx, "new"); err != nil {
		t.Fatal(err)
	}
	doc, err = store.Load()
	if err != nil || doc.Bindings["new"] != binding {
		t.Fatalf("lost account on logout: %v", err)
	}
	if _, err := store.Delete(ctx, "new", nil); err != nil {
		t.Fatal(err)
	}
	doc, err = store.Load()
	if err != nil || len(doc.Bindings) != 0 || doc.CredentialStoreID == uuid.Nil() {
		t.Fatalf("unexpected state after deletion: %+v, %v", doc.State, err)
	}
}

func TestInvalidStateIsPreserved(t *testing.T) {
	store := oauthStore(t)
	path := filepath.Join(store.Dir, "state.json")
	binding := testBinding("alice")
	duplicate, err := json.Marshal(State{
		Version: stateVersion, CredentialStoreID: uuid.New(), CredentialStorage: storageKeyring,
		Bindings: map[string]ProfileState{"work": binding, "other": binding},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ raw, code string }{
		{`{"version":2}`, "CONFIG_VERSION_UNSUPPORTED"},
		{`{"version":1,"unknown":true}`, "CONFIG_INVALID"},
		{`{"version":1}{}`, "CONFIG_INVALID"},
		{`{"version":1,"credentialStorage":"keyring"}`, "CONFIG_INVALID"},
		{`{"version":1,"credentialStoreId":"../../dir"}`, "CONFIG_INVALID"},
		{string(duplicate), "CONFIG_INVALID"},
	} {
		if err := os.WriteFile(path, []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		requireCode(t, store.Use(t.Context(), "work"), tc.code)
		if saved, err := os.ReadFile(path); err != nil || string(saved) != tc.raw {
			t.Fatalf("invalid state was overwritten: %v", err)
		}
	}
}

func TestFailedStateWriteRemovesOnlyNewCredentials(t *testing.T) {
	keyring.MockInitWithError(keyring.ErrUnsupportedPlatform)
	t.Cleanup(keyring.MockInit)
	store := oauthStore(t)
	ctx := t.Context()
	path := filepath.Join(store.Dir, "state.json")

	// Leave no room for an additional field in state.json.
	fill := func() {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data = bytes.Replace(data, []byte("work"), bytes.Repeat([]byte("x"), maxConfigSize-len(data)), 1)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	checkFiles := func(want int) {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(store.Dir, "*.enc"))
		if err != nil || len(files) != want {
			t.Fatalf("expected %d encrypted files, got %v, %v", want, files, err)
		}
	}

	fill()
	_, err := store.EnsureDPoPKey(ctx, true, testKey)
	requireCode(t, err, "CONFIG_INVALID")
	checkFiles(0)

	if err := store.Use(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnsureDPoPKey(ctx, true, testKey); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSession(ctx, "work", doc.Profiles["work"].Profile, testBinding("alice"), []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, "other", Profile{Installation: "cloud"}); err != nil {
		t.Fatal(err)
	}
	doc, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	fill()
	err = store.SaveSession(ctx, "other", doc.Profiles["other"].Profile, testBinding("bob"), []byte("new"))
	requireCode(t, err, "CONFIG_INVALID")
	checkFiles(2)

	work := doc.Profiles["work"].Profile
	updated := work.ProfileState
	updated.DPoPDisabled = true
	err = store.SaveSession(ctx, "work", work, updated, []byte("replacement"))
	requireCode(t, err, "CONFIG_INVALID")
	if data, err := store.ReadSession("work"); err != nil || string(data) != "original" {
		t.Fatalf("lost existing session: %v", err)
	}
}
