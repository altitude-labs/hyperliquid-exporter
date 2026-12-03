package config

import "testing"

func TestReplicaDataDirFollowsNodeHomeFlag(t *testing.T) {
	t.Setenv("NODE_HOME", "/env/hl")

	cfg := LoadConfig(&Flags{NodeHome: "/data/hl"})

	if cfg.ReplicaDataDir != "/data/hl/data/replica_cmds" {
		t.Fatalf("ReplicaDataDir = %q, want /data/hl/data/replica_cmds", cfg.ReplicaDataDir)
	}
}

func TestReplicaDataDirFlagOverride(t *testing.T) {
	cfg := LoadConfig(&Flags{NodeHome: "/data/hl", ReplicaDataDir: "/mnt/replica"})

	if cfg.ReplicaDataDir != "/mnt/replica" {
		t.Fatalf("ReplicaDataDir = %q, want /mnt/replica", cfg.ReplicaDataDir)
	}
}

func TestReplicaDataDirDefaultsToEnvNodeHome(t *testing.T) {
	t.Setenv("NODE_HOME", "/env/hl")

	cfg := LoadConfig(&Flags{})

	if cfg.ReplicaDataDir != "/env/hl/data/replica_cmds" {
		t.Fatalf("ReplicaDataDir = %q, want /env/hl/data/replica_cmds", cfg.ReplicaDataDir)
	}
}
