package main

import (
	"strings"
	"testing"

	"ironlink/daemon/internal/api"
)

// TestListNodesNullProfileNode: a stored node with "profile": null and no
// group is neither dialable nor a group. list_nodes used to dereference its
// nil profile and take the whole daemon down; the store now rejects such a
// profile at load, so the verb returns an error reply instead.
func TestListNodesNullProfileNode(t *testing.T) {
	prof := strings.Replace(subVerbsProfile, `"nodes": []`,
		`"nodes":[{"id":"n1","sub_id":null,"profile":null,"preferences":{"core_override":null}}]`, 1)
	m := managerWithProfile(t, prof)
	resp := m.listNodes(api.Request{Command: api.CmdListNodes})
	if resp.Status != api.StatusError || !strings.Contains(resp.Message, "n1") {
		t.Fatalf("list_nodes = %+v, want an error naming node n1", resp)
	}
}
