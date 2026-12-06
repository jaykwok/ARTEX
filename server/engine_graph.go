package server

import (
	"context"
	"fmt"
	"log"
	"strconv"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/einoruntime/checkpoint"
	"github.com/cloudwego/eino/compose"
)

const (
	graphNodeGate           = "gate"
	graphNodePlanner        = "planner"
	graphNodeGoalVerify     = "goal_verify"
	graphNodeWorkerDispatch = "worker_dispatch"
)

// TaskGraphState flows through the compiled Eino compose.Graph driving each
// top-level planning & dispatch cycle while preserving per-intent worker
// handles (ControlWork, KillWork, SteerWork, ExecuteWithMessage).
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

// buildTaskGraph compiles ARTEX's top-level event-driven orchestration loop as
// a native CloudWeGo Eino compose.Graph:
//
//	START -> gate --(skip)--> END
//	              \-(plan)--> planner -> goal_verify --(complete)--> END
//	                                                 \--(dispatch)--> worker_dispatch -> END
func (e *Engine) buildTaskGraph() (compose.Runnable[*TaskGraphState, *TaskGraphState], error) {
	g := compose.NewGraph[*TaskGraphState, *TaskGraphState]()

	if err := g.AddLambdaNode(graphNodeGate, compose.InvokableLambda(e.graphGateNode)); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(graphNodePlanner, compose.InvokableLambda(e.graphPlannerNode)); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(graphNodeGoalVerify, compose.InvokableLambda(e.graphGoalVerifyNode)); err != nil {
		return nil, err
	}
	if err := g.AddLambdaNode(graphNodeWorkerDispatch, compose.InvokableLambda(e.graphWorkerDispatchNode)); err != nil {
		return nil, err
	}

	if err := g.AddEdge(compose.START, graphNodeGate); err != nil {
		return nil, err
	}
	if err := g.AddBranch(graphNodeGate, compose.NewGraphBranch(
		func(_ context.Context, st *TaskGraphState) (string, error) {
			if st == nil || st.Skip {
				return compose.END, nil
			}
			return graphNodePlanner, nil
		},
		map[string]bool{compose.END: true, graphNodePlanner: true},
	)); err != nil {
		return nil, err
	}
	if err := g.AddEdge(graphNodePlanner, graphNodeGoalVerify); err != nil {
		return nil, err
	}
	if err := g.AddBranch(graphNodeGoalVerify, compose.NewGraphBranch(
		func(_ context.Context, st *TaskGraphState) (string, error) {
			if st == nil || st.GoalMet {
				return compose.END, nil
			}
			return graphNodeWorkerDispatch, nil
		},
		map[string]bool{compose.END: true, graphNodeWorkerDispatch: true},
	)); err != nil {
		return nil, err
	}
	if err := g.AddEdge(graphNodeWorkerDispatch, compose.END); err != nil {
		return nil, err
	}

	opts := []compose.GraphCompileOption{compose.WithGraphName("artex_task_engine")}
	if e.m != nil && e.m.pg != nil {
		opts = append(opts, compose.WithCheckPointStore(checkpoint.NewSQLiteCheckPointStore(e.m.pg)))
	}
	return g.Compile(context.Background(), opts...)
}

func (e *Engine) ensureTaskGraph() compose.Runnable[*TaskGraphState, *TaskGraphState] {
	e.graphOnce.Do(func() {
		r, err := e.buildTaskGraph()
		if err != nil {
			log.Printf("[engine] compile Eino task graph failed: %v", err)
			return
		}
		e.taskGraph = r
	})
	return e.taskGraph
}

func (e *Engine) workWakeChan(taskID string) chan struct{} {
	v, _ := e.workWake.LoadOrStore(taskID, make(chan struct{}, 1))
	return v.(chan struct{})
}

func (e *Engine) wakeWorkers(taskID string) {
	ch := e.workWakeChan(taskID)
	select {
	case ch <- struct{}{}:
	default:
	}
}

// runPlanGraph invokes the compiled Eino compose.Graph for one planning &
// dispatch round of task t.
func (e *Engine) runPlanGraph(ctx context.Context, t *Task, src string) (*TaskGraphState, error) {
	g := e.ensureTaskGraph()
	if g == nil {
		return nil, fmt.Errorf("task graph unavailable")
	}
	return g.Invoke(ctx, &TaskGraphState{
		Task:          t,
		TriggerSource: src,
	})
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
