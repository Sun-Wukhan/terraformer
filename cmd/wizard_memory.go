// Copyright 2026 The Terraformer Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// The wizard remembers the last successfully validated choices in
// ~/.terraformer/wizard.json and offers them as the prompt defaults on
// the next interactive run, so repeat imports take a handful of Enters
// instead of the full interview. The file never contains credentials:
// only the same non-secret answers the wizard already shows on screen.
// Loading is silent on any failure (missing, unreadable or corrupt
// file): the wizard simply falls back to its built-in defaults.

type wizardDefaults struct {
	Provider      string          `json:"provider,omitempty"`
	Resources     []string        `json:"resources,omitempty"`
	Projects      []string        `json:"projects,omitempty"`
	Regions       []string        `json:"regions,omitempty"`
	Profile       string          `json:"profile,omitempty"`
	ResourceGroup string          `json:"resource_group,omitempty"`
	VaultAddress  string          `json:"vault_address,omitempty"`
	Backend       backendDefaults `json:"backend"`
}

type backendDefaults struct {
	Kind             string `json:"kind,omitempty"`
	Organization     string `json:"organization,omitempty"`
	WorkspacePrefix  string `json:"workspace_prefix,omitempty"`
	GCSBucket        string `json:"gcs_bucket,omitempty"`
	GCSPrefix        string `json:"gcs_prefix,omitempty"`
	S3Bucket         string `json:"s3_bucket,omitempty"`
	S3Region         string `json:"s3_region,omitempty"`
	S3KeyPrefix      string `json:"s3_key_prefix,omitempty"`
	S3DynamoDBTable  string `json:"s3_dynamodb_table,omitempty"`
	HTTPAddress      string `json:"http_address,omitempty"`
	HTTPLockAddress  string `json:"http_lock_address,omitempty"`
	HTTPUnlockAddres string `json:"http_unlock_address,omitempty"`
	HTTPUsername     string `json:"http_username,omitempty"`
}

// wizardDefaultsPath locates the remembered-defaults file. The
// TERRAFORMER_WIZARD_DEFAULTS environment variable overrides it
// (used by tests and by anyone who keeps their home elsewhere).
func wizardDefaultsPath() string {
	if p := os.Getenv("TERRAFORMER_WIZARD_DEFAULTS"); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "."
	}
	return filepath.Join(home, ".terraformer", "wizard.json")
}

// loadWizardDefaults reads the remembered defaults. Any problem at all
// returns the zero value: a broken memory file must never break the
// wizard.
func loadWizardDefaults(path string) wizardDefaults {
	var d wizardDefaults
	data, err := os.ReadFile(path)
	if err != nil {
		return d
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return wizardDefaults{}
	}
	return d
}

// saveWizardDefaults persists cfg as the remembered defaults. The
// directory is 0700 and the file 0600: the contents are not secret,
// but they are nobody else's business either.
func saveWizardDefaults(path string, cfg wizardConfig) error {
	d := wizardDefaults{
		Provider:      cfg.Provider,
		Resources:     cfg.Resources,
		Projects:      cfg.Projects,
		Regions:       cfg.Regions,
		Profile:       cfg.Profile,
		ResourceGroup: cfg.ResourceGroup,
		VaultAddress:  cfg.VaultAddress,
		Backend: backendDefaults{
			Kind:             cfg.Backend.Kind,
			Organization:     cfg.Backend.Organization,
			WorkspacePrefix:  cfg.Backend.WorkspacePrefix,
			GCSBucket:        cfg.Backend.GCSBucket,
			GCSPrefix:        cfg.Backend.GCSPrefix,
			S3Bucket:         cfg.Backend.S3Bucket,
			S3Region:         cfg.Backend.S3Region,
			S3KeyPrefix:      cfg.Backend.S3KeyPrefix,
			S3DynamoDBTable:  cfg.Backend.S3DynamoDBTable,
			HTTPAddress:      cfg.Backend.HTTPAddress,
			HTTPLockAddress:  cfg.Backend.HTTPLockAddress,
			HTTPUnlockAddres: cfg.Backend.HTTPUnlockAddres,
			HTTPUsername:     cfg.Backend.HTTPUsername,
		},
	}
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	// WriteFile only applies the mode when creating the file; tighten
	// a pre-existing looser file too.
	return os.Chmod(path, 0o600)
}

// prefillFromDefaults copies remembered values into cfg fields the
// user did not set on this command line. changed reports whether a
// flag was explicitly set; explicit flags always win over memory.
func prefillFromDefaults(cfg *wizardConfig, d wizardDefaults, changed func(name string) bool) {
	if !changed("provider") && cfg.Provider == "" {
		cfg.Provider = d.Provider
	}
	if !changed("resources") && len(cfg.Resources) == 0 {
		cfg.Resources = d.Resources
	}
	if !changed("projects") && len(cfg.Projects) == 0 {
		cfg.Projects = d.Projects
	}
	if !changed("regions") && len(cfg.Regions) == 0 {
		cfg.Regions = d.Regions
	}
	if !changed("profile") && cfg.Profile == "" {
		cfg.Profile = d.Profile
	}
	if !changed("resource-group") && cfg.ResourceGroup == "" {
		cfg.ResourceGroup = d.ResourceGroup
	}
	if !changed("address") && cfg.VaultAddress == "" {
		cfg.VaultAddress = d.VaultAddress
	}
	b := d.Backend
	if !changed("backend") && b.Kind != "" {
		cfg.Backend.Kind = b.Kind
	}
	if !changed("backend-org") && cfg.Backend.Organization == "" {
		cfg.Backend.Organization = b.Organization
	}
	if !changed("backend-workspace-prefix") && cfg.Backend.WorkspacePrefix == "" {
		cfg.Backend.WorkspacePrefix = b.WorkspacePrefix
	}
	if !changed("backend-bucket") {
		if cfg.Backend.GCSBucket == "" {
			cfg.Backend.GCSBucket = b.GCSBucket
		}
		if cfg.Backend.S3Bucket == "" {
			cfg.Backend.S3Bucket = b.S3Bucket
		}
	}
	if !changed("backend-prefix") && cfg.Backend.GCSPrefix == "" {
		cfg.Backend.GCSPrefix = b.GCSPrefix
	}
	if !changed("backend-region") && cfg.Backend.S3Region == "" {
		cfg.Backend.S3Region = b.S3Region
	}
	if !changed("backend-key-prefix") && cfg.Backend.S3KeyPrefix == "" {
		cfg.Backend.S3KeyPrefix = b.S3KeyPrefix
	}
	if !changed("backend-dynamodb-table") && cfg.Backend.S3DynamoDBTable == "" {
		cfg.Backend.S3DynamoDBTable = b.S3DynamoDBTable
	}
	if !changed("backend-address") && cfg.Backend.HTTPAddress == "" {
		cfg.Backend.HTTPAddress = b.HTTPAddress
	}
	if !changed("backend-lock-address") && cfg.Backend.HTTPLockAddress == "" {
		cfg.Backend.HTTPLockAddress = b.HTTPLockAddress
	}
	if !changed("backend-unlock-address") && cfg.Backend.HTTPUnlockAddres == "" {
		cfg.Backend.HTTPUnlockAddres = b.HTTPUnlockAddres
	}
	if !changed("backend-username") && cfg.Backend.HTTPUsername == "" {
		cfg.Backend.HTTPUsername = b.HTTPUsername
	}
}
