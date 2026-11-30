package workspace

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkspacePackage_ExposesRepoConfigLoader(t *testing.T) {
	repoRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoRoot, ".rig.yaml"), []byte("seed:\n  copy: []\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if _, err := loadRepoConfig(repoRoot); err != nil {
		t.Fatalf("expected loader to parse config, got %v", err)
	}
}

func repoWithConfig(t *testing.T, config string) string {
	t.Helper()
	repoRoot := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoRoot, ".rig.yaml"), []byte(config), 0o644))
	return repoRoot
}

func TestLoadRepoConfig_ReadsTheSetupTimeout(t *testing.T) {
	repoRoot := repoWithConfig(t, "seed:\n  setup_script: setup.sh\n  setup_timeout: 1h30m\n")

	config, err := loadRepoConfig(repoRoot)

	require.NoError(t, err)
	require.Equal(t, 90*time.Minute, config.Seed.SetupTimeout)
}

func TestLoadRepoConfig_SetupTimeoutDefaultsToFifteenMinutes(t *testing.T) {
	repoRoot := repoWithConfig(t, "seed:\n  setup_script: setup.sh\n")

	config, err := loadRepoConfig(repoRoot)

	require.NoError(t, err)
	require.Equal(t, 15*time.Minute, config.Seed.SetupTimeout)
}

func TestLoadRepoConfig_RejectsASetupTimeoutThatIsNotAPositiveDuration(t *testing.T) {
	tests := map[string]string{
		"zero":                "0",
		"negative":            "-5m",
		"not a duration":      "soon",
		"number with no unit": "30",
		"empty":               "",
		"list":                "[30m]",
	}
	for name, value := range tests {
		t.Run(name, func(t *testing.T) {
			repoRoot := repoWithConfig(t, "seed:\n  setup_script: setup.sh\n  setup_timeout: "+value+"\n")

			_, err := loadRepoConfig(repoRoot)

			require.EqualError(t, err,
				"invalid .rig.yaml: seed.setup_timeout must be a positive duration such as 30m")
		})
	}
}
