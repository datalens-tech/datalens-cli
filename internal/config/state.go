package config

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"uuid"
)

const stateVersion = 1

type State struct {
	Version           int                     `json:"version"`
	CurrentProfile    string                  `json:"currentProfile,omitempty"`
	CredentialStoreID uuid.UUID               `json:"credentialStoreId,omitzero"`
	CredentialStorage string                  `json:"credentialStorage,omitempty"`
	Bindings          map[string]ProfileState `json:"profiles,omitempty"`
}

type ProfileState struct {
	ProfileID    uuid.UUID `json:"id"`
	SubjectID    string    `json:"subjectId"`
	DPoPDisabled bool      `json:"dpopDisabled,omitempty"`
}

func loadState(dir string) (State, error) {
	data, err := readPrivateFile(filepath.Join(dir, "state.json"), "state file")
	if err != nil {
		return State{}, err
	}
	if data == nil {
		return State{Version: stateVersion}, nil
	}

	var state State
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if !json.Valid(data) || decoder.Decode(&state) != nil {
		return State{}, failure("CONFIG_INVALID", "Invalid state.json. Check the local CLI state.")
	}
	if state.Version != stateVersion {
		return State{}, failure("CONFIG_VERSION_UNSUPPORTED", "Unsupported state.json version. Use a CLI version that supports this file.")
	}
	switch state.CredentialStorage {
	case "":
		if state.CredentialStoreID != uuid.Nil() || len(state.Bindings) > 0 {
			return State{}, failure("CONFIG_INVALID", "Missing credentialStorage in state.json.")
		}
	case storageKeyring, storageFile:
		if state.CredentialStoreID == uuid.Nil() {
			return State{}, failure("CONFIG_INVALID", "Missing credentialStoreId in state.json.")
		}
	default:
		return State{}, failure("CONFIG_INVALID", "Unknown credentialStorage in state.json.")
	}
	seen := make(map[uuid.UUID]bool)
	for name, binding := range state.Bindings {
		if !ValidProfileName(name) || binding.ProfileID == uuid.Nil() || seen[binding.ProfileID] || !ValidSubjectID(binding.SubjectID) {
			return State{}, failure("CONFIG_INVALID", "Invalid or duplicate profile binding in state.json.")
		}
		seen[binding.ProfileID] = true
	}
	return state, nil
}
