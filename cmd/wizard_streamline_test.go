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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNeedsPrompts(t *testing.T) {
	cases := []struct {
		name string
		cfg  wizardConfig
		want bool
	}{
		{"complete google", wizardConfig{Provider: "google", Resources: []string{"networks"}, Projects: []string{"p"}}, false},
		{"google missing projects", wizardConfig{Provider: "google", Resources: []string{"networks"}}, true},
		{"missing resources", wizardConfig{Provider: "google", Projects: []string{"p"}}, true},
		{"missing provider", wizardConfig{Resources: []string{"networks"}}, true},
		{"unknown provider", wizardConfig{Provider: "nosuch", Resources: []string{"x"}}, true},
		{"complete aws", wizardConfig{Provider: "aws", Resources: []string{"ec2"}}, false},
		{"azure missing resource group", wizardConfig{Provider: "azure", Resources: []string{"vm"}}, true},
		{"azure complete", wizardConfig{Provider: "azure", Resources: []string{"vm"}, ResourceGroup: "*"}, false},
		{"s3 backend missing bucket", wizardConfig{Provider: "aws", Resources: []string{"ec2"}, Backend: backendConfig{Kind: "s3", S3Region: "us-east-1"}}, true},
		{"s3 backend missing region", wizardConfig{Provider: "aws", Resources: []string{"ec2"}, Backend: backendConfig{Kind: "s3", S3Bucket: "b"}}, true},
		{"s3 backend complete", wizardConfig{Provider: "aws", Resources: []string{"ec2"}, Backend: backendConfig{Kind: "s3", S3Bucket: "b", S3Region: "us-east-1"}}, false},
		{"hcp backend missing org", wizardConfig{Provider: "google", Resources: []string{"networks"}, Projects: []string{"p"}, Backend: backendConfig{Kind: "hcp"}}, true},
		{"vault needs nothing extra", wizardConfig{Provider: "vault", Resources: []string{"generic_secret"}}, false},
	}
	for _, tc := range cases {
		if got := needsPrompts(tc.cfg); got != tc.want {
			t.Errorf("%s: needsPrompts = %v, want %v (missing: %v)", tc.name, got, tc.want, missingAnswers(tc.cfg))
		}
	}
}

func TestApplyQuickDefaults(t *testing.T) {
	cfg := wizardConfig{Provider: "google", Projects: []string{"p"}}
	applyQuickDefaults(&cfg)
	if len(cfg.Resources) != 1 || cfg.Resources[0] != "*" {
		t.Fatalf("quick resources = %v, want [*]", cfg.Resources)
	}
	if cfg.Backend.Kind != "local" {
		t.Fatalf("quick backend = %q, want local", cfg.Backend.Kind)
	}
	if len(cfg.Regions) != 1 || cfg.Regions[0] != "global" {
		t.Fatalf("quick google regions = %v, want [global]", cfg.Regions)
	}
	if needsPrompts(cfg) {
		t.Fatalf("quick google config still needs prompts: %v", missingAnswers(cfg))
	}

	awsCfg := wizardConfig{Provider: "aws"}
	applyQuickDefaults(&awsCfg)
	if awsCfg.Profile != "default" {
		t.Fatalf("quick aws profile = %q, want default", awsCfg.Profile)
	}

	// Quick must not override answers the user did supply.
	set := wizardConfig{Provider: "aws", Resources: []string{"ec2"}, Backend: backendConfig{Kind: "s3", S3Bucket: "b", S3Region: "r"}}
	applyQuickDefaults(&set)
	if len(set.Resources) != 1 || set.Resources[0] != "ec2" || set.Backend.Kind != "s3" {
		t.Fatalf("quick overrode supplied answers: %+v", set)
	}
}

func TestWizardDefaultsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "wizard.json")
	cfg := wizardConfig{
		Provider:      "google",
		Resources:     []string{"networks", "firewall"},
		Projects:      []string{"my-project"},
		Regions:       []string{"global"},
		Profile:       "default",
		ResourceGroup: "rg1",
		VaultAddress:  "http://127.0.0.1:8200",
		Backend: backendConfig{
			Kind:         "s3",
			S3Bucket:     "state-bucket",
			S3Region:     "us-east-1",
			S3KeyPrefix:  "terraformer",
			GCSBucket:    "gcs-bucket",
			Organization: "my-org",
		},
	}
	if err := saveWizardDefaults(path, cfg); err != nil {
		t.Fatalf("save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("defaults file perm = %o, want 600", perm)
	}
	d := loadWizardDefaults(path)
	if d.Provider != "google" || len(d.Resources) != 2 || d.Projects[0] != "my-project" ||
		d.Backend.Kind != "s3" || d.Backend.S3Bucket != "state-bucket" || d.Backend.Organization != "my-org" {
		t.Fatalf("round trip mismatch: %+v", d)
	}

	// Prefill must restore the saved choices into an empty config and
	// leave flag-set fields alone.
	fresh := wizardConfig{Backend: backendConfig{Kind: "local"}}
	prefillFromDefaults(&fresh, d, func(name string) bool { return name == "backend" })
	if fresh.Provider != "google" || len(fresh.Resources) != 2 || fresh.Backend.S3Bucket != "state-bucket" {
		t.Fatalf("prefill mismatch: %+v", fresh)
	}
	if fresh.Backend.Kind != "local" {
		t.Fatalf("prefill overrode a flag-set backend kind: %q", fresh.Backend.Kind)
	}
}

func TestWizardDefaultsCorruptAndMissing(t *testing.T) {
	dir := t.TempDir()
	if d := loadWizardDefaults(filepath.Join(dir, "absent.json")); d.Provider != "" || len(d.Resources) != 0 {
		t.Fatalf("missing file should load as zero defaults, got %+v", d)
	}
	bad := filepath.Join(dir, "wizard.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := loadWizardDefaults(bad); d.Provider != "" || d.Backend.Kind != "" {
		t.Fatalf("corrupt file should load as zero defaults, got %+v", d)
	}
}

// withWizardTestEnv points the remembered-defaults file at a temp path
// and gives the command an EOF stdin, so any attempt to prompt fails
// loudly instead of hanging.
func withWizardTestEnv(t *testing.T) {
	t.Helper()
	t.Setenv("TERRAFORMER_WIZARD_DEFAULTS", filepath.Join(t.TempDir(), "wizard.json"))
	empty, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = empty
	t.Cleanup(func() {
		os.Stdin = old
		_ = empty.Close()
	})
}

func TestWizardFlagCompleteSkipsPrompts(t *testing.T) {
	withWizardTestEnv(t)
	cmd := newWizardCmd()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--provider", "google", "--resources", "networks", "--projects", "demo-project", "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("flag-complete wizard run: %v", err)
	}
	if !strings.Contains(out.String(), "terraformer import google --resources=networks --projects=demo-project") {
		t.Fatalf("summary should print the command, got:\n%s", out.String())
	}
}

func TestWizardQuickSkipsPrompts(t *testing.T) {
	withWizardTestEnv(t)
	cmd := newWizardCmd()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--quick", "grafana", "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("quick wizard run: %v", err)
	}
	if !strings.Contains(out.String(), "import grafana '--resources=*'") {
		t.Fatalf("quick run should import all grafana services, got:\n%s", out.String())
	}
}

func TestWizardIncompleteFlagsFallBackToPrompts(t *testing.T) {
	withWizardTestEnv(t)
	cmd := newWizardCmd()
	var out strings.Builder
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--provider", "google"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "input closed") {
		t.Fatalf("expected the no-input error from the prompt path, got: %v", err)
	}
}
