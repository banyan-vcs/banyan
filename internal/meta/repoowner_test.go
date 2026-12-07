package meta

// The repository owner's storage and wire shape (docs/design/branch-protection.md
// §6): one JSON shape for the public face and the cluster wire alike — the
// contract's RepoSummary and RepoOwnerResponse name the field `owner`.
import (
	"encoding/json"
	"testing"

	"github.com/banyan-vcs/banyan/internal/model"
)

func TestRepoInfoCarriesTheOwner(t *testing.T) {
	wire, err := json.Marshal(RepoInfo{ID: "r", Algo: model.SHA1, DefaultBranch: "main", Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(wire, &keys); err != nil {
		t.Fatal(err)
	}
	if keys["owner"] != "alice" {
		t.Fatalf("the wire does not carry the owner: %s", wire)
	}
	// A record that names no owner leaves the field out rather than sending
	// an empty name.
	bare, err := json.Marshal(RepoInfo{ID: "r", Algo: model.SHA1, DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	keys = nil
	if err := json.Unmarshal(bare, &keys); err != nil {
		t.Fatal(err)
	}
	if _, present := keys["owner"]; present {
		t.Fatalf("an ownerless record carries the field: %s", bare)
	}

	var back RepoInfo
	if err := json.Unmarshal([]byte(`{"id":"r","default_branch":"dev","owner":"bob"}`), &back); err != nil {
		t.Fatal(err)
	}
	if back.ID != "r" || back.DefaultBranch != "dev" || back.Owner != "bob" {
		t.Fatalf("decoded record = %+v", back)
	}
	// A peer that predates the field answers no owner.
	back = RepoInfo{}
	if err := json.Unmarshal([]byte(`{"id":"r"}`), &back); err != nil {
		t.Fatal(err)
	}
	if back.ID != "r" || back.Owner != "" {
		t.Fatalf("record without the field = %+v", back)
	}
}

// RecordOwner reads the record half alone: the named owner, nobody else,
// and nothing for an unknown repository.
func TestRecordOwner(t *testing.T) {
	ms := NewMemoryMetaStore()
	ctx := t.Context()
	if err := ms.CreateRepo(ctx, "r", model.SHA1); err != nil {
		t.Fatal(err)
	}
	if RecordOwner(ctx, ms, "alice", "r") {
		t.Fatal("a repository without an owner has an owner")
	}
	if err := ms.SetRepoOwner(ctx, "r", "alice"); err != nil {
		t.Fatal(err)
	}
	if !RecordOwner(ctx, ms, "alice", "r") {
		t.Fatal("the recorded owner is not answered")
	}
	if RecordOwner(ctx, ms, "bob", "r") || RecordOwner(ctx, ms, "", "r") {
		t.Fatal("someone else is answered as the owner")
	}
	if RecordOwner(ctx, ms, "alice", "nope") {
		t.Fatal("an unknown repository has an owner")
	}
}
