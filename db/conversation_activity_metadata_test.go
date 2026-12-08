package db

import (
	"encoding/json"
	"testing"
)

func TestConvActivityMetadataOnHistoryAndPoll(t *testing.T) {
	d, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	c, err := d.CreateConversation("mainagent", "history", nil)
	if err != nil {
		t.Fatal(err)
	}
	tag := json.RawMessage(`{"subagent":{"parent_tool_use_id":"call","id":"review-1","role":"review"}}`)
	for _, metadata := range []json.RawMessage{nil, tag} {
		if _, err := d.AppendConvActivity(c.ID, Activity{Kind: "text", Metadata: metadata}); err != nil {
			t.Fatal(err)
		}
	}
	history, more, err := d.ConvActivityPage(c.ID, 0, 2)
	if err != nil || more {
		t.Fatalf("history: more=%v err=%v", more, err)
	}
	poll, _, err := d.ConvActivityList(c.ID, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, rows := range [][]Activity{history, poll} {
		if len(rows) != 2 || string(rows[0].Metadata) != "{}" || string(rows[1].Metadata) != string(tag) {
			t.Fatalf("lost activity metadata: %+v", rows)
		}
	}
}
