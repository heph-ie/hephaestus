package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/heph-ie/hephaestus/pkg/api"
)

// The artifact lifecycle contract: one named case table (testdata/artifact-cases.json) drives
// both the store rules asserted here and the web predicates asserted by Vitest, so the UI and
// the server cannot drift apart silently. The expectation vocabulary is what the API actually
// distinguishes: "ok", "conflict" (a live transfer or an unfinished import), "unavailable"
// (the caller cannot see or manage the artifact) and "not_found" (binding misses).
type artifactCaseFile struct {
	ServerOnly []string `json:"serverOnly"`
	Narrowings []string `json:"narrowings"`
	Artifacts  []struct {
		Key      string `json:"key"`
		Tenant   string `json:"tenant"`
		Owner    string `json:"owner"`
		Kind     string `json:"kind"`
		Name     string `json:"name"`
		PageOnly bool   `json:"pageOnly"`
		Versions []struct {
			Version         int     `json:"version"`
			Status          string  `json:"status"`
			Import          *string `json:"import"`
			CanRetryArchive bool    `json:"canRetryArchive"`
		} `json:"versions"`
	} `json:"artifacts"`
	Cases []struct {
		ID       string `json:"id"`
		Artifact string `json:"artifact"`
		Actor    struct {
			Username string `json:"username"`
			Tenant   string `json:"tenant"`
			Creator  bool   `json:"creator"`
			Owned    bool   `json:"owned"`
			Role     string `json:"role"`
		} `json:"actor"`
		Target int `json:"target"`
		Expect struct {
			Server *struct {
				Binding        string `json:"binding"`
				DeleteArtifact string `json:"deleteArtifact"`
				DeleteVersion  string `json:"deleteVersion"`
				Publish        string `json:"publish"`
				ResumeRecovery string `json:"resumeRecovery"`
			} `json:"server"`
		} `json:"expect"`
	} `json:"cases"`
}

func loadArtifactCases(t *testing.T) artifactCaseFile {
	t.Helper()
	raw, err := os.ReadFile("testdata/artifact-cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec artifactCaseFile
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	return spec
}

// seedArtifactCases builds the store fixture of one case: the lab group with its members and
// every non-page-only artifact of the table, with versions, publication statuses and imports
// seeded from the spec. Uploads are marked cleaned so the uncleaned-upload rule, which the
// payload cannot express, stays a server-only check.
func seedArtifactCases(t *testing.T, spec artifactCaseFile, artifactKey string) (*Store, string) {
	t.Helper()
	ctx := t.Context()
	db := groupStore(t)
	if _, err := db.db.ExecContext(ctx, db.bind(`INSERT INTO tenants (id,issuer,username,email,namespace,auth_source,status,role,created_at)
		VALUES ('admin','issuer','admin','','u-admin','local','active','admin',1)`)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateGroup(ctx, api.CreateGroupRequest{DisplayName: "lab"}, "admin"); err != nil {
		t.Fatal(err)
	}
	platform := api.UserInfo{Username: "admin", Role: "admin"}
	for name, role := range map[string]string{"alice": "member", "bob": "admin", "carol": "member"} {
		if err := db.SetGroupMember(ctx, platform, "lab", name, role); err != nil {
			t.Fatal(err)
		}
	}
	var id string
	for _, art := range spec.Artifacts {
		if art.PageOnly {
			continue
		}
		a, v1, err := db.CreateArtifact(ctx, art.Tenant, art.Owner, art.Kind, art.Name, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		versions := map[int]api.ArtifactVersion{v1.Version: v1}
		for i, specVersion := range art.Versions {
			if specVersion.Version == v1.Version {
				continue
			}
			v, err := db.AddArtifactVersion(ctx, art.Tenant, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if v.Version != specVersion.Version {
				t.Fatalf("%s version %d: created v%d", art.Name, specVersion.Version, v.Version)
			}
			_ = i
			versions[v.Version] = v
		}
		for _, specVersion := range art.Versions {
			if specVersion.Status != "private" {
				if _, err := db.db.ExecContext(ctx, db.bind(`UPDATE artifact_versions SET status=? WHERE artifact_id=? AND version=?`),
					specVersion.Status, a.ID, specVersion.Version); err != nil {
					t.Fatal(err)
				}
			}
			if specVersion.Import == nil {
				continue
			}
			v := versions[specVersion.Version]
			upload := ArtifactUpload{ID: art.Key + "-up-" + v.ID, VersionID: v.ID, TenantID: art.Tenant, Group: "lab",
				Size: 1, Expires: time.Now().Add(time.Hour).Unix()}
			if err := db.StartArtifactUpload(ctx, a.ID, upload); err != nil {
				t.Fatal(err)
			}
			if *specVersion.Import == "awaiting_upload" {
				continue
			}
			if err := db.ConfirmArtifactUpload(ctx, a.ID, upload, `archive:{"upload":"`+upload.ID+`"}`); err != nil {
				t.Fatal(err)
			}
			switch *specVersion.Import {
			case "importing":
			case "imported":
				if err := db.FinishArtifactImport(ctx, v.ID, true, "", 1); err != nil {
					t.Fatal(err)
				}
			case "failed":
				if err := db.FinishArtifactImport(ctx, v.ID, false, "boom", 0); err != nil {
					t.Fatal(err)
				}
			case "recovery_paused":
				imp, err := db.ArtifactImports(ctx)
				if err != nil {
					t.Fatal(err)
				}
				paused, found := findArtifactImport(imp, v.ID)
				if !found {
					t.Fatalf("%s v%d: no import to pause", art.Name, v.Version)
				}
				if err := db.BeginArchiveRecovery(ctx, paused, time.Now().Add(-time.Minute).Unix()); err != nil {
					t.Fatal(err)
				}
				// The pause takes the armed deadline as its CAS value, so re-read what Begin wrote.
				if imp, err = db.ArtifactImports(ctx); err != nil {
					t.Fatal(err)
				}
				paused, _ = findArtifactImport(imp, v.ID)
				if err := db.PauseArchiveRecovery(ctx, paused); err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatalf("%s v%d: unseedable import state %s", art.Name, v.Version, *specVersion.Import)
			}
		}
		if _, err := db.db.ExecContext(ctx, db.bind(`UPDATE artifact_uploads SET cleaned=TRUE WHERE version_id IN
			(SELECT id FROM artifact_versions WHERE artifact_id=?)`), a.ID); err != nil {
			t.Fatal(err)
		}
		if art.Key == artifactKey {
			id = a.ID
		}
	}
	if id == "" {
		t.Fatalf("case names unknown artifact %q", artifactKey)
	}
	return db, id
}

func findArtifactImport(imports []ArtifactImport, versionID string) (ArtifactImport, bool) {
	for _, imp := range imports {
		if imp.ID == versionID {
			return imp, true
		}
	}
	return ArtifactImport{}, false
}

// resultOf maps a store error onto the contract vocabulary. The messages are part of the API
// surface: only the transfer and import refusals are conflicts, everything else the caller
// cannot act on is unavailable.
func resultOf(err error) string {
	var detail api.Error
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, sql.ErrNoRows):
		return "not_found"
	case errors.As(err, &detail) && detail.Code == "CONFLICT" && strings.Contains(detail.Message, "transfer"):
		return "conflict"
	case errors.As(err, &detail) && detail.Code == "CONFLICT" && strings.Contains(detail.Message, "import"):
		return "conflict"
	default:
		return "unavailable"
	}
}

// TestArtifactLifecycleContract drives the five store operations of every case against a fresh
// fixture. A publication that ends "ok" rewrites the version status the other operations read,
// so those cases publish on a second seed; every other publication is a refusal or a no-op
// that leaves no state behind, and the whole case runs on one seed in an order whose
// mutations cannot change a later expectation.
func TestArtifactLifecycleContract(t *testing.T) {
	spec := loadArtifactCases(t)
	for _, tc := range spec.Cases {
		t.Run(tc.ID, func(t *testing.T) {
			if tc.Expect.Server == nil {
				t.Skip("page-only case: unknown states violate the schema CHECK constraints")
			}
			art := spec.Artifacts[0]
			for _, candidate := range spec.Artifacts {
				if candidate.Key == tc.Artifact {
					art = candidate
				}
			}
			ctx := t.Context()
			// The sheets and forms bind a personal version as me/ while it is private and under
			// its owner's name once published, mirroring the source strings they offer.
			specTarget := art.Versions[0]
			for _, v := range art.Versions {
				if v.Version == tc.Target {
					specTarget = v
				}
			}
			private := !strings.HasPrefix(art.Owner, "group/") && specTarget.Status != "approved"
			ownerRef := art.Owner
			if private {
				ownerRef = "me"
			}

			db, id := seedArtifactCases(t, spec, tc.Artifact)
			_, bindErr := db.ArtifactBinding(ctx, "u-"+tc.Actor.Username, ownerRef, art.Name, tc.Target, private)
			if got := resultOf(bindErr); got != tc.Expect.Server.Binding {
				t.Fatalf("binding = %q (%v), want %q", got, bindErr, tc.Expect.Server.Binding)
			}
			// A publication that ends "ok" mutates, so it alone runs on a second seed; every
			// other publication leaves no state behind and runs before the mutating chain,
			// whose deletions the publication's version read would otherwise trip over.
			if tc.Expect.Server.Publish != "ok" {
				if _, pubErr := db.RequestPublication(ctx, tc.Actor.Tenant, id, tc.Target, false, tc.Actor.Role == "admin"); resultOf(pubErr) != tc.Expect.Server.Publish {
					t.Fatalf("publish = %q (%v), want %q", resultOf(pubErr), pubErr, tc.Expect.Server.Publish)
				}
			}
			// The server's recovery path reads the version under the caller's tenant first and
			// only then resumes; a pre-read miss is its own refusal, while a resume that finds
			// no paused import is the API's conflict.
			v, resumeErr := db.PrivateArtifactVersion(ctx, tc.Actor.Tenant, id, tc.Target)
			resumed := "unavailable"
			if resumeErr == nil {
				resumed = "ok"
				if err := db.ResumeArchiveRecovery(ctx, tc.Actor.Tenant, "lab", v.ID); err != nil {
					resumed = "conflict"
				}
			}
			if resumed != tc.Expect.Server.ResumeRecovery {
				t.Fatalf("resume = %q (%v), want %q", resumed, resumeErr, tc.Expect.Server.ResumeRecovery)
			}
			if a, err := db.Artifact(ctx, tc.Actor.Tenant, id); err == nil &&
				(a.Owned != tc.Actor.Owned || a.Creator != tc.Actor.Creator) {
				t.Fatalf("artifact flags = owned %v creator %v, want %v/%v", a.Owned, a.Creator, tc.Actor.Owned, tc.Actor.Creator)
			}
			if got := resultOf(db.DeleteArtifactVersion(ctx, tc.Actor.Tenant, id, tc.Target)); got != tc.Expect.Server.DeleteVersion {
				t.Fatalf("delete version = %q, want %q", got, tc.Expect.Server.DeleteVersion)
			}
			if got := resultOf(db.DeleteArtifact(ctx, tc.Actor.Tenant, id, tc.Actor.Role == "admin")); got != tc.Expect.Server.DeleteArtifact {
				t.Fatalf("delete artifact = %q, want %q", got, tc.Expect.Server.DeleteArtifact)
			}
			if tc.Expect.Server.Publish == "ok" {
				pubDB, pubID := seedArtifactCases(t, spec, tc.Artifact)
				if _, pubErr := pubDB.RequestPublication(ctx, tc.Actor.Tenant, pubID, tc.Target, false, tc.Actor.Role == "admin"); resultOf(pubErr) != tc.Expect.Server.Publish {
					t.Fatalf("publish = %q (%v), want %q", resultOf(pubErr), pubErr, tc.Expect.Server.Publish)
				}
			}
		})
	}
}
