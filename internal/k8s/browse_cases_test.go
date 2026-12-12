package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/heph-ie/hephaestus/pkg/api"
)

// The contract table's server expectations cover the file-browse scope too: one named sample
// set locks what artifactScope serves on the server and what the sheet offers on the page, so
// the two ends cannot drift — a copying or unknown-status version answers NOT_FOUND here and
// hides its Browse button there.
func TestArtifactScopeMatchesTheContractTable(t *testing.T) {
	raw, err := os.ReadFile("../../internal/store/testdata/artifact-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Artifacts []struct {
			Key      string `json:"key"`
			Owner    string `json:"owner"`
			Kind     string `json:"kind"`
			Name     string `json:"name"`
			PageOnly bool   `json:"pageOnly"`
			Versions []struct {
				Version int    `json:"version"`
				Status  string `json:"status"`
			} `json:"versions"`
		} `json:"artifacts"`
		Cases []struct {
			ID       string `json:"id"`
			Artifact string `json:"artifact"`
			Target   int    `json:"target"`
			Expect   struct {
				Server *struct {
					Browse bool `json:"browse"`
				} `json:"server"`
			} `json:"expect"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	transfers := &Transfers{}
	for _, c := range spec.Cases {
		t.Run(c.ID, func(t *testing.T) {
			if c.Expect.Server == nil {
				t.Skip("page-only case: unknown states violate the schema CHECK constraints")
			}
			art := spec.Artifacts[0]
			for _, candidate := range spec.Artifacts {
				if candidate.Key == c.Artifact {
					art = candidate
				}
			}
			v := api.ArtifactVersion{ID: art.Key + "-v", Status: art.Versions[0].Status, Owner: art.Owner, Name: art.Name, Type: art.Kind, Version: art.Versions[0].Version}
			for _, version := range art.Versions {
				if version.Version == c.Target {
					v.Status, v.Version = version.Status, version.Version
				}
			}
			_, _, err := transfers.artifactScope(context.Background(), "u-alice", v)
			var detail api.Error
			unavailable := errors.As(err, &detail) && detail.Code == "NOT_FOUND"
			if c.Expect.Server.Browse && err != nil {
				t.Fatalf("browse = %v, want the version served", err)
			}
			if !c.Expect.Server.Browse && !unavailable {
				t.Fatalf("browse = %v, want the version unavailable", err)
			}
		})
	}
}
