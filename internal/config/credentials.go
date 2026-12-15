package config

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/denisbrodbeck/machineid"
	"github.com/zalando/go-keyring"
)

const (
	storageKeyring = "keyring"
	storageFile    = "file"
	dpopAccount    = "dpop-key"
)

// Scope the key and all sessions to the same configuration directory, even
// when two installations use the same profile names.
type credentials struct {
	dir, service string
	storage      string
}

func (s Store) credentials(storage string) (credentials, error) {
	dir, err := filepath.Abs(s.Dir)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return credentials{}, failure("CONFIG_IO", "Cannot resolve the configuration directory.")
	}
	return credentials{dir: dir, service: fmt.Sprintf("datalens-cli-%x", sha256.Sum256([]byte(dir))), storage: storage}, nil
}

// Only a missing system provider warrants automatic fallback. A denied or
// cancelled unlock and an oversized item must never change storage.
func unavailable(err error) bool {
	return errors.Is(err, keyring.ErrUnsupportedPlatform) || errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, exec.ErrNotFound) || platformUnavailable(err)
}

func storageError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var problem *Error
	if errors.As(err, &problem) {
		return problem
	}
	if errors.Is(err, keyring.ErrSetDataTooBig) {
		return failure("CONFIG_IO", "The Cloud session exceeds the system keyring item size limit.")
	}
	return failure("CONFIG_IO", "Cannot access the system keyring. Check that it is available and unlocked, then retry.")
}

func (c credentials) get(account string) ([]byte, error) {
	switch c.storage {
	case "":
		return nil, nil
	case storageKeyring:
		value, err := keyring.Get(c.service, account)
		if errors.Is(err, keyring.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return []byte(value), nil
	case storageFile:
		data, err := readPrivateFile(c.path(account), "encrypted credential")
		if err != nil || data == nil {
			return nil, err
		}
		aead, err := fileCipher()
		if err != nil {
			return nil, err
		}
		plain, err := aead.Open(nil, nil, data, []byte(c.service+"/"+account))
		if err != nil {
			return nil, failure("CONFIG_IO", "Cannot decrypt the Cloud credential. Check the machine, user and configuration directory.")
		}
		return plain, nil
	default:
		return nil, failure("CONFIG_INVALID", "Unknown credential storage.")
	}
}

func (c credentials) set(ctx context.Context, account string, data []byte) error {
	if c.storage == storageKeyring {
		value := string(data)
		if err := keyring.Set(c.service, account, value); err != nil {
			return err
		}
		// A successful provider command alone does not guarantee persistence.
		// Verify the entry before using a new key or retiring a legacy session.
		saved, err := keyring.Get(c.service, account)
		if err != nil || saved != value {
			return failure("CONFIG_IO", "Cannot verify the saved Cloud credential. Check your system keyring and retry.")
		}
		return nil
	}
	if c.storage != storageFile {
		return failure("CONFIG_INVALID", "Cloud credential storage is not initialized.")
	}
	aead, err := fileCipher()
	if err != nil {
		return err
	}
	sealed := aead.Seal(nil, nil, data, []byte(c.service+"/"+account))
	return writePrivateFile(ctx, c.path(account), sealed)
}

func (c credentials) path(account string) string {
	return filepath.Join(c.dir, account+".enc")
}

func (c credentials) remove(account string) error {
	if c.storage == storageKeyring {
		if err := keyring.Delete(c.service, account); err != nil && !errors.Is(err, keyring.ErrNotFound) {
			return storageError(err)
		}
	}
	if c.storage == storageFile {
		return removePrivateFile(c.path(account))
	}
	return nil
}

// This fallback only protects copied files. Anyone with the machine ID and
// user ID can derive the same key. Keep owner-only permissions as well.
func fileCipher() (cipher.AEAD, error) {
	id, err := machineid.ID()
	if err != nil || strings.TrimSpace(id) == "" || id == "uninitialized" {
		return nil, failure("CONFIG_IO", "Cannot determine the machine ID for encrypted credential storage.")
	}
	u, err := user.Current()
	if err != nil || u.Uid == "" {
		return nil, failure("CONFIG_IO", "Cannot determine the user ID for encrypted credential storage.")
	}
	key := sha256.Sum256([]byte("datalens-cli/v1\x00" + id + "\x00" + u.Uid))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (s Store) readCredential(account string) ([]byte, error) {
	doc, err := s.Load()
	if err != nil {
		return nil, err
	}
	c, err := s.credentials(doc.CredentialStorage)
	if err != nil {
		return nil, err
	}
	data, err := c.get(account)
	if err != nil {
		return nil, storageError(err)
	}
	return data, nil
}

func (s Store) ReadDPoPKey() ([]byte, error) {
	return s.readCredential(dpopAccount)
}

// EnsureDPoPKey serializes first sign-ins across profiles. Only sign-in may
// generate a key. Refresh must never silently replace a lost key.
func (s Store) EnsureDPoPKey(ctx context.Context, generate func() ([]byte, error)) ([]byte, bool, error) {
	lock, err := s.lockCredential(ctx, dpopAccount)
	if err != nil {
		return nil, false, err
	}
	defer lock.Close()
	doc, err := s.Load()
	if err != nil {
		return nil, false, err
	}
	c, err := s.credentials(doc.CredentialStorage)
	if err != nil {
		return nil, false, err
	}
	if c.storage == "" {
		c.storage = storageKeyring
	}
	key, err := c.ensureKey(ctx, generate)
	if doc.CredentialStorage == "" && unavailable(err) {
		c.storage = storageFile
		key, err = c.ensureKey(ctx, generate)
	}
	if err != nil {
		return nil, false, storageError(err)
	}
	if doc.CredentialStorage == "" {
		err = s.mutate(ctx, func(current *Document) error {
			current.CredentialStorage = c.storage
			return nil
		})
		if err != nil {
			return nil, false, err
		}
	}
	return key, c.storage == storageFile, nil
}

func (c credentials) ensureKey(ctx context.Context, generate func() ([]byte, error)) ([]byte, error) {
	key, err := c.get(dpopAccount)
	if err != nil || key != nil {
		return key, err
	}
	key, err = generate()
	if err != nil {
		return nil, failure("CONFIG_IO", "Cannot generate the Cloud DPoP key.")
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if err := c.set(ctx, dpopAccount, key); err != nil {
		return nil, err
	}
	return key, nil
}
