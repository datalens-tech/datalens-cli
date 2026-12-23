package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSessionLockIsPerProfile(t *testing.T) {
	store := oauthStore(t)
	ctx := t.Context()
	if _, err := store.EnsureDPoPKey(ctx, false, testKey); err != nil {
		t.Fatal(err)
	}
	doc, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	profile := doc.Profiles["work"].Profile
	binding := testBinding("user")
	if err := store.SaveSession(ctx, "work", profile, binding, []byte("original")); err != nil {
		t.Fatal(err)
	}
	profile.ProfileState = binding

	path := filepath.Join(store.Dir, "."+sessionAccount(binding.ProfileID)+".lock")
	t.Run("busy session", func(t *testing.T) {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(path)

		for name, change := range map[string]func(context.Context) error{
			"login": func(ctx context.Context) error {
				return store.SaveSession(ctx, "work", profile, binding, []byte("new"))
			},
			"refresh": func(ctx context.Context) error {
				_, err := store.SaveRefreshedSession(ctx, "work", profile, []byte("new"))
				return err
			},
			"logout": func(ctx context.Context) error { return store.DeleteSession(ctx, "work") },
			"delete": func(ctx context.Context) error {
				_, err := store.Delete(ctx, "work", nil)
				return err
			},
		} {
			wait, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
			err := change(wait)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s did not wait for the session lock: %v", name, err)
			}
		}

		if data, err := store.ReadSession("work"); err != nil || string(data) != "original" {
			t.Fatalf("cannot read the original session: %v", err)
		}
		if err := store.Create(ctx, "other", Profile{Installation: "cloud"}); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteSession(ctx, "other"); err != nil {
			t.Fatal(err)
		}
	})

	changed := profile
	changed.SubjectID = "another-user"
	_, err = store.SaveRefreshedSession(ctx, "work", changed, []byte("new"))
	requireCode(t, err, "PROFILE_CHANGED")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed refresh left a session lock file")
	}

	if err := os.WriteFile(filepath.Join(store.Dir, ".config.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.SaveRefreshedSession(ctx, "work", profile, []byte("new")); err != nil || !ok {
		t.Fatalf("refresh while config is locked: %v", err)
	}
	if err := store.DeleteSession(ctx, "work"); err != nil {
		t.Fatalf("logout while config is locked: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("logout left a session lock file")
	}
}
