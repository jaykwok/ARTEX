package server

import (
	"context"
	"fmt"
	"log"
	"strconv"

	"github.com/jaykwok/artex/agent"
	"github.com/jaykwok/artex/db"
	"github.com/jaykwok/artex/internal/einoruntime/trace"
)

// TaskGraphState holds the state for one top-level planning & dispatch cycle
// while preserving per-intent worker handles (ControlWork, KillWork, SteerWork,
// ExecuteWithMessage).
type TaskGraphState struct {
	Task          *Task
	TriggerSource string // "edge" | "heartbeat" | "manual"
	Planner       *agent.Planner
	Skip          bool
	SkipReason    string
	RoundNum      int
	GoalMet       bool
	GoalMetReason string
	PlanErr       error
	Dispatched    bool
}

func (e *Engine) workWakeChan(taskID string) chan struct{} {
	v, _ := e.workWake.LoadOrStore(taskID, make(chan struct{}, 16))
	return v.(chan struct{})
}

func (e *Engine) wakeWorkers(taskID string) {
	ch := e.workWakeChan(taskID)
	// Fill up to buffer capacity so all idle workers wake in parallel when
	// planner dispatches multiple intents in one round.
	for i := 0; i < cap(ch); i++ {
		select {
		case ch <- struct{}{}:
		default:
			return
		}
	}
}

// runPlanGraph executes one planning & dispatch cycle for task t directly:
// gate -> planner -> goal_verify -> worker_dispatch.
func (e *Engine) runPlanGraph(ctx context.Context, t *Task, src string) (*TaskGraphState, error) {
	st := &TaskGraphState{
		Task:          t,
		TriggerSource: src,
	}
	if _, err := e.graphGateNode(ctx, st); err != nil || st.Skip {
		return st, err
	}
	if _, err := e.graphPlannerNode(ctx, st); err != nil || st.Skip {
		return st, err
	}
	if _, err := e.graphGoalVerifyNode(ctx, st); err != nil || st.GoalMet {
		return st, err
	}
	return e.graphWorkerDispatchNode(ctx, st)
}

func (e *Engine) graphGateNode(_ context.Context, st *TaskGraphState) (*TaskGraphState, error) {
	t := st.Task
	if t == nil {
		st.Skip, st.SkipReason = true, "nil_task"
		return st, nil
	}
	planner, _ := e.snapshotFor(t)
	if planner == nil {
		st.Skip, st.SkipReason = true, "llm_unconfigured"
		return st, nil
	}
	if e.IsPaused(t.ID) {
		st.Skip, st.SkipReason = true, "paused"
		return st, nil
	}
	if e.IsDeleting(t.ID) {
		st.Skip, st.SkipReason = true, "deleting"
		return st, nil
	}
	if isTerminalStatus(t.lifecycleSnapshot().Status) {
		st.Skip, st.SkipReason = true, "terminal"
		return st, nil
	}
	if e.isSettling(t.ID) {
		st.Skip, st.SkipReason = true, "settling"
		return st, nil
	}
	// Goalless (human-directed intent) branch: skip Planner when all goals are
	// already closed; auto-finish once no active intents remain.
	if open, err := t.Store.HasOpenGoal(); err == nil && !open {
		t.drainTriggers()
		if active, err := t.Store.HasActiveIntent(); err == nil && !active {
			if won, err := e.m.SetTaskStatusGuarded(t.ID, "done"); err != nil {
				log.Printf("[goalless] task %s 收尾落 done 失败: %v", t.ID, err)
			} else if won {
				e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
					Summary: "目标已全部达成，直投意图已执行完毕，任务结束"})
			}
		}
		st.Skip, st.SkipReason = true, "goalless"
		return st, nil
	}
	st.Planner = planner
	return st, nil
}

func (e *Engine) graphPlannerNode(ctx context.Context, st *TaskGraphState) (*TaskGraphState, error) {
	t := st.Task
	if !e.beginTaskOperation(t.ID) {
		st.Skip, st.SkipReason = true, "deleting"
		return st, nil
	}
	defer e.decInflight(t.ID)

	e.stampFirstRun(t)
	e.touch(t.ID)
	emit := func(r db.Activity) { e.emitActivity(t, r) }
	ectx := e.clockCtx(e.execContextFor(ctx, t.ID), t, false)
	if ectx.Err() != nil || e.IsDeleting(t.ID) {
		st.Skip, st.SkipReason = true, "cancelled"
		return st, nil
	}

	log.Printf("[planner] task %s 规划中…(%s 触发)", t.ID, st.TriggerSource)
	st.RoundNum = e.nextPlannerRound(t.ID)
	e.emitActivity(t, db.Activity{Worker: "planner", Kind: "round",
		Summary: fmt.Sprintf("第 %d 轮规划", st.RoundNum)})
	triggers := t.drainTriggers()
	taskIDInt, _ := strconv.ParseInt(t.ID, 10, 64)

	ectx = trace.WithRoot(ectx, trace.RootMeta{TaskID: t.ID, SessionID: "planner"})
	ectx = agent.WithDeltaSink(ectx, func(kind, delta string) {
		e.publishTaskDelta(t.ID, "planner", nil, nil, kind, delta)
	})

	e.BeginLLMCall(t.ID)
	met, reason, err := st.Planner.Plan(ectx, taskIDInt, e.m.assets, t.Store, t.Goal, triggers, emit)
	e.EndLLMCall(t.ID)

	st.GoalMet = met
	st.GoalMetReason = reason
	if err != nil && ectx.Err() == nil {
		st.PlanErr = err
		log.Printf("[planner] task %s 规划出错: %v", t.ID, err)
	}
	e.touch(t.ID)
	return st, nil
}

func (e *Engine) graphGoalVerifyNode(_ context.Context, st *TaskGraphState) (*TaskGraphState, error) {
	t := st.Task
	if st.Skip {
		return st, nil
	}
	if st.GoalMet {
		log.Printf("[planner] task %s 判定目标达成: %s", t.ID, st.GoalMetReason)
		if err := e.m.SetTaskStatus(t.ID, "done"); err != nil {
			log.Printf("[planner] task %s 标记完成落库失败: %v", t.ID, err)
		}
		e.cancelExec(t.ID, agent.AbortGoalMet)
		return st, nil
	}
	if st.PlanErr == nil {
		log.Printf("[planner] task %s 规划完成", t.ID)
	}
	return st, nil
}

func (e *Engine) graphWorkerDispatchNode(_ context.Context, st *TaskGraphState) (*TaskGraphState, error) {
	t := st.Task
	if t == nil || st.Skip || st.GoalMet {
		return st, nil
	}
	if has, err := t.Store.HasActiveIntent(); err == nil && has {
		e.wakeWorkers(t.ID)
		st.Dispatched = true
	}
	return st, nil
}
