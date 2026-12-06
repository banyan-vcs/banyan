package meta

// The repository owner's storage and wire shape (docs/design/branch-protection.md
// §6): the public JSON of a repository record does not change until the
// HTTP contract declares the field, while the cluster wire (the refs
// service to its gateways) already carries it.
import (
	"encoding/json"
	"testing"

	"github.com/banyan-vcs/banyan/internal/model"
)

func TestRepoInfoKeepsOwnerOffThePublicJSON(t *testing.T) {
	wire, err := json.Marshal(RepoInfo{ID: "r", Algo: model.SHA1, DefaultBranch: "main", Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(wire, &keys); err != nil {
		t.Fatal(err)
	}
	if _, present := keys["owner"]; present {
		t.Fatalf("the public JSON carries the owner: %s", wire)
	}

	// The refs wire does: RepoRecord spells it out beside the record.
	record, err := json.Marshal(RepoRecord{RepoInfo: RepoInfo{ID: "r", DefaultBranch: "main"}, Owner: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"id":"r","algo":0,"default_branch":"main","owner":"alice"}`; string(record) != want {
		t.Fatalf("refs wire = %s, want %s", record, want)
	}
	var back RepoRecord
	if err := json.Unmarshal([]byte(`{"id":"r","default_branch":"dev","owner":"bob"}`), &back); err != nil {
		t.Fatal(err)
	}
	if info := back.info(); info.ID != "r" || info.DefaultBranch != "dev" || info.Owner != "bob" {
		t.Fatalf("decoded record = %+v", info)
	}
	// A refs service that predates the field answers an empty owner.
	back = RepoRecord{}
	if err := json.Unmarshal([]byte(`{"id":"r"}`), &back); err != nil {
		t.Fatal(err)
	}
	if info := back.info(); info.ID != "r" || info.Owner != "" {
		t.Fatalf("record without the field = %+v", info)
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
