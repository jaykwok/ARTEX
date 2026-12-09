package db

import (
	"context"
	"fmt"
	"strconv"
	"testing"
)

func TestResetRunningIntentsKeepsApprovalParked(t *testing.T) {
	d := openTestDB(t)
	task, err := d.CreateTask("t", "g", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID := task.ID
	es := d.Exploration(task.ExplorationID)
	iid, err := es.AddIntent(map[string]any{"summary": "needs approval"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := es.SetNodeState(iid, "running"); err != nil {
		t.Fatal(err)
	}
	ref := fmt.Sprintf("exp%d-worker-i%d", task.ExplorationID, iid)
	owner := EinoOwner{TaskID: taskID, ExplorationID: task.ExplorationID}
	if err := d.SaveEinoCheckpoint(context.Background(), "ckpt-"+ref, owner, "worker", ref, []byte("state")); err != nil {
		t.Fatal(err)
	}
	pid, err := d.CreateInterceptPending(0, 0, strconv.FormatInt(task.ID, 10), "worker", "Bash", []byte(`{"command":"id"}`), "ask")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AttachInterceptCheckpoint(pid, "ckpt-"+ref, "intr-1", "worker", ref, "deny", nil); err != nil {
		t.Fatal(err)
	}

	// A restart must not re-open an intent that is parked on a pending approval.
	if n, err := es.ResetRunningIntents(); err != nil || n != 0 {
		t.Fatalf("reset parked intent: n=%d err=%v", n, err)
	}
	node, err := es.GetNode(iid)
	if err != nil || node == nil || node.State != "running" {
		t.Fatalf("parked intent state = %+v err=%v", node, err)
	}

	// Once the decision is resolved, a restart may reset it normally.
	if _, err := d.ClaimInterceptDecision(pid, "denied"); err != nil {
		t.Fatal(err)
	}
	if n, err := es.ResetRunningIntents(); err != nil || n != 1 {
		t.Fatalf("reset resolved intent: n=%d err=%v", n, err)
	}
}

func TestClaimInterceptDecisionWritesExecutionAudit(t *testing.T) {
	d := openTestDB(t)
	pid, err := d.CreateInterceptPending(0, 0, "", "worker", "Bash", []byte(`{}`), "ask", &InterceptAudit{
		RunID: "run-1", ToolUseID: "tool-1", Correlation: "exact", ExecutionStatus: "not_started",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := d.ClaimInterceptDecision(pid, "allowed")
	if err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	detail, err := d.GetInterceptDetail(pid)
	if err != nil || detail == nil || detail.Audit == nil {
		t.Fatalf("detail=%+v err=%v", detail, err)
	}
	if detail.Audit.EffectiveAction != "allow" || detail.Audit.ExecutionStatus != "awaiting_result" {
		t.Fatalf("audit after claim = %+v", detail.Audit)
	}
	if err := d.CompleteIntercept(pid, "run-1", "tool-1", "succeeded", "uid=0", false); err != nil {
		t.Fatal(err)
	}
	detail, _ = d.GetInterceptDetail(pid)
	if detail.Audit == nil || detail.Audit.ExecutionStatus != "succeeded" || detail.Audit.Output != "uid=0" {
		t.Fatalf("audit after completion = %+v", detail.Audit)
	}
}

func TestRevokeConversationAndTaskRunnerApprovals(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	// 1. Conversation approvals: intercept_pending.runner_ref ("conv-<id>") differs
	// from eino_checkpoints.runner_ref ("<agentKey>:conv-<id>"), so revocation
	// must key on conversation_id and clear both tables atomically.
	conv, err := d.CreateConversation("pentest", "stop parked", nil)
	if err != nil {
		t.Fatal(err)
	}
	if revoked, err := d.RevokeConversationApprovals(conv.ID); err != nil || revoked {
		t.Fatalf("idle revoke: revoked=%v err=%v", revoked, err)
	}
	convRef := fmt.Sprintf("conv-%d", conv.ID)
	cpID := "chat:" + convRef
	if err := d.SaveEinoCheckpoint(ctx, cpID, EinoOwner{ConversationID: conv.ID}, "chat", "pentest:"+convRef, []byte("ckpt")); err != nil {
		t.Fatal(err)
	}
	pid, err := d.CreateInterceptPending(0, conv.ID, "", "pentest", "Bash", []byte(`{"command":"id"}`), "ask", &InterceptAudit{
		RunID: "r1", ToolUseID: "t1", Correlation: "exact", ExecutionStatus: "not_started",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AttachInterceptCheckpoint(pid, cpID, "intr-conv", "chat", convRef, "deny", nil); err != nil {
		t.Fatal(err)
	}

	revoked, err := d.RevokeConversationApprovals(conv.ID)
	if err != nil || !revoked {
		t.Fatalf("parked conv revoke: revoked=%v err=%v", revoked, err)
	}
	meta, err := d.GetInterceptCheckpointMeta(pid)
	if err != nil || meta == nil || meta.Status != "denied" {
		t.Fatalf("pending meta after conv revoke = %+v err=%v", meta, err)
	}
	detail, _ := d.GetInterceptDetail(pid)
	if detail == nil || detail.Audit == nil || detail.Audit.EffectiveAction != "deny" || detail.Audit.ExecutionStatus != "not_executed" {
		t.Fatalf("audit after conv revoke = %+v", detail)
	}
	if _, ok, err := d.LoadEinoCheckpoint(ctx, cpID); err != nil || ok {
		t.Fatalf("checkpoint survived conv revoke: ok=%v err=%v", ok, err)
	}
	if revoked, err := d.RevokeConversationApprovals(conv.ID); err != nil || revoked {
		t.Fatalf("second conv revoke should be idle: revoked=%v err=%v", revoked, err)
	}

	// 2. Task runner approvals: stopping mainagent must revoke mainagent only and
	// leave sibling worker approvals on the same task untouched.
	task, err := d.CreateTask("main-stop", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskIDStr := strconv.FormatInt(task.ID, 10)
	owner := EinoOwner{TaskID: task.ID, ExplorationID: task.ExplorationID}
	mainCP := fmt.Sprintf("main:exp%d-main", task.ExplorationID)
	workerCP := fmt.Sprintf("worker:exp%d-worker-i1", task.ExplorationID)
	if err := d.SaveEinoCheckpoint(ctx, mainCP, owner, "mainagent", fmt.Sprintf("exp%d-main", task.ExplorationID), []byte("m")); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveEinoCheckpoint(ctx, workerCP, owner, "worker", fmt.Sprintf("exp%d-worker-i1", task.ExplorationID), []byte("w")); err != nil {
		t.Fatal(err)
	}
	mainPID, err := d.CreateInterceptPending(0, 0, taskIDStr, "mainagent", "Bash", []byte(`{}`), "ask")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AttachInterceptCheckpoint(mainPID, mainCP, "intr-m", "mainagent", fmt.Sprintf("exp%d-main", task.ExplorationID), "deny", nil); err != nil {
		t.Fatal(err)
	}
	workerPID, err := d.CreateInterceptPending(0, 0, taskIDStr, "worker", "Bash", []byte(`{}`), "ask")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AttachInterceptCheckpoint(workerPID, workerCP, "intr-w", "worker", fmt.Sprintf("exp%d-worker-i1", task.ExplorationID), "deny", nil); err != nil {
		t.Fatal(err)
	}

	revoked, err = d.RevokeTaskRunnerApprovals(taskIDStr, "mainagent")
	if err != nil || !revoked {
		t.Fatalf("mainagent revoke: revoked=%v err=%v", revoked, err)
	}
	if m, _ := d.GetInterceptCheckpointMeta(mainPID); m == nil || m.Status != "denied" {
		t.Fatalf("mainagent pending not denied: %+v", m)
	}
	if _, ok, _ := d.LoadEinoCheckpoint(ctx, mainCP); ok {
		t.Fatal("mainagent checkpoint survived revoke")
	}
	if w, _ := d.GetInterceptCheckpointMeta(workerPID); w == nil || w.Status != "pending" {
		t.Fatalf("sibling worker pending was disturbed: %+v", w)
	}
	if _, ok, _ := d.LoadEinoCheckpoint(ctx, workerCP); !ok {
		t.Fatal("sibling worker checkpoint was deleted")
	}
	if revoked, err := d.RevokeTaskRunnerApprovals(taskIDStr, "mainagent"); err != nil || revoked {
		t.Fatalf("second mainagent revoke should be idle: revoked=%v err=%v", revoked, err)
	}
}
