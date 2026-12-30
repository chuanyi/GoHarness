package subagent

import (
	"testing"

	"gocordis/cordis"

	"go-harness/core/session"
	persistence "go-harness/core/session-persistence"
)

type listHome struct{ dir string }

func (h listHome) SessionsDirPath() string { return h.dir }

// seedSubagentSessions stages a live store + persistence with a parent and
// three subagent sessions: one live continuable child, one cold one-shot
// child, one live creation-window child (no descriptor yet), and one
// grandchild below the live child.
func seedSubagentSessions(t *testing.T) (*cordis.Context, *session.Store, string, []string) {
	t.Helper()
	ctx := cordis.New()
	homeDir := t.TempDir()
	if _, err := ctx.Provide("home", listHome{dir: homeDir}, nil); err != nil {
		t.Fatal(err)
	}
	store := session.NewStore(ctx)
	pst := persistence.NewStore(ctx, homeDir)

	parent := store.Prepare("parent_1", session.PrepareOptions{Cwd: "E:/w"})

	// live continuable child with an own descriptor.
	childDesc := SeedDescriptorTurn("child_1", nil, DescriptorData{
		Version: SubagentDescriptorVersion, Mode: DescriptorModeContinuable, Provider: "spawn", Label: "活的子",
	})
	child := store.PrepareWithSeed("child_1", session.PrepareOptions{
		ParentSession: "parent_1", Origin: "subagent", DelegationDepth: 1, Cwd: "E:/w",
	}, 0)
	child.Append("subagent/descriptor", childDesc[len(childDesc)-1].Data)

	// live creation-window child: origin subagent, no descriptor yet.
	store.Prepare("child_window", session.PrepareOptions{
		ParentSession: "parent_1", Origin: "subagent", DelegationDepth: 1, Cwd: "E:/w",
	})

	// cold one-shot child in persistence only.
	coldDesc := SeedDescriptorTurn("child_cold", nil, DescriptorData{
		Version: SubagentDescriptorVersion, Mode: DescriptorModeOneShot, Provider: "fork", Label: "冷的子",
	})
	cold := session.NewStore(ctx).PrepareWithSeed("child_cold", session.PrepareOptions{
		ParentSession: "parent_1", Origin: "subagent", DelegationDepth: 1, Cwd: "E:/w",
	}, 0)
	cold.Append("subagent/descriptor", coldDesc[0].Data)
	if err := pst.Create(cold); err != nil {
		t.Fatal(err)
	}

	// grandchild below the live child (continuable, in persistence only).
	grandDesc := SeedDescriptorTurn("grand_1", nil, DescriptorData{
		Version: SubagentDescriptorVersion, Mode: DescriptorModeContinuable, Provider: "spawn", Label: "孙子",
	})
	grand := session.NewStore(ctx).PrepareWithSeed("grand_1", session.PrepareOptions{
		ParentSession: "child_1", Origin: "subagent", DelegationDepth: 2, Cwd: "E:/w",
	}, 0)
	grand.Append("subagent/descriptor", grandDesc[0].Data)
	if err := pst.Create(grand); err != nil {
		t.Fatal(err)
	}

	if _, err := ctx.Provide("sessions", store, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide("sessionPersistence", pst, nil); err != nil {
		t.Fatal(err)
	}
	_ = parent
	return ctx, store, "parent_1", []string{"child_1", "child_window", "child_cold", "grand_1"}
}

// TestListChildren: direct children come back live-preferred with the
// creation-window child omitted and the cold child served from
// persistence.
func TestListChildren(t *testing.T) {
	ctx, _, parentID, _ := seedSubagentSessions(t)
	r := NewRuntime(ctx)
	rows, err := r.ListChildren(parentID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want 2 (live child + cold child; creation-window omitted)", rows)
	}
	var live, cold *SubagentListEntry
	for i := range rows {
		switch rows[i].ID {
		case "child_1":
			live = &rows[i]
		case "child_cold":
			cold = &rows[i]
		}
	}
	if live == nil || live.Activity != "inactive" || live.Mode != DescriptorModeContinuable || live.Label != "活的子" {
		t.Fatalf("live child row = %+v", live)
	}
	if !live.HasChildren {
		t.Fatal("live child must report the grandchild (hasChildren)")
	}
	if cold == nil || cold.Activity != "inactive" || cold.Mode != DescriptorModeOneShot || cold.Label != "冷的子" {
		t.Fatalf("cold child row = %+v", cold)
	}
}

// TestListDescendants: the pre-order walk annotates parentId and depth and
// traverses through the live child into the grandchild.
func TestListDescendants(t *testing.T) {
	ctx, _, parentID, _ := seedSubagentSessions(t)
	r := NewRuntime(ctx)
	rows, err := r.ListDescendants(parentID)
	if err != nil {
		t.Fatal(err)
	}
	var grand *SubagentDescendantListEntry
	for i := range rows {
		if rows[i].ID == "grand_1" {
			grand = &rows[i]
		}
	}
	if grand == nil {
		t.Fatalf("descendant rows = %+v, grandchild missing", rows)
	}
	if grand.ParentID != "child_1" || grand.Depth != 2 {
		t.Fatalf("grandchild position = parent %s depth %d, want child_1 / 2", grand.ParentID, grand.Depth)
	}
}

// TestListChildrenCorruptDiagnostic: a settled candidate whose fold throws
// produces one corrupt diagnostic without breaking the listing.
func TestListChildrenCorruptDiagnostic(t *testing.T) {
	ctx, store, parentID, _ := seedSubagentSessions(t)
	bad := store.PrepareWithSeed("child_bad", session.PrepareOptions{
		ParentSession: "parent_1", Origin: "subagent", DelegationDepth: 1, Cwd: "E:/w",
	}, 0)
	bad.Append("subagent/descriptor", map[string]any{
		"version": SubagentDescriptorVersion, "mode": DescriptorModeContinuable, "provider": "spawn", "label": "坏的", "surprise": 1,
	})
	r := NewRuntime(ctx)
	rows, err := r.ListChildren(parentID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if row.ID == "child_bad" && row.Kind == "diagnostic" && row.Reason == "corrupt" {
			found = true
		}
	}
	if !found {
		t.Fatalf("corrupt diagnostic missing from rows: %+v", rows)
	}
}
