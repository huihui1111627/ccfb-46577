package main

import "testing"

// 手工核对过的关键规则用例

// 规则：脚本入口（sh 是 PID 1）不转发信号 → 应用收不到 → 超时强杀
func TestScriptEntrySigKilled(t *testing.T) {
	s := baseScenario("t", "", entryScript(ScriptLine{Op: "run"}),
		ProgramSpec{Name: "server", Beh: behGraceful(2000, true)})
	r := RunScenario(s)
	if !r.SigKilled {
		t.Fatal("脚本入口应被强杀")
	}
	if r.StopDurationMs != 30000 {
		t.Fatalf("应在 30s 超时被杀，实际 %dms", r.StopDurationMs)
	}
	for _, name := range r.ReachedByTerm {
		if name == "server(pid=2)" {
			t.Fatal("应用不应收到 SIGTERM")
		}
	}
}

// 规则：exec 入口 + 优雅退出 → 干净退出，耗时=清理时间
func TestExecGraceful(t *testing.T) {
	s := baseScenario("t", "", entryExec(),
		ProgramSpec{Name: "server", Beh: behGraceful(2000, true)})
	r := RunScenario(s)
	if r.SigKilled || len(r.SurvivorsAtKill) > 0 {
		t.Fatalf("应干净退出: sigkilled=%v survivors=%v", r.SigKilled, r.SurvivorsAtKill)
	}
	if r.StopDurationMs != 2000 {
		t.Fatalf("退出耗时应为 2000ms，实际 %dms", r.StopDurationMs)
	}
}

// 规则：PID 1 没注册处理器的信号被内核丢弃（应用是 PID 1 时“默认终止”不生效）
func TestPid1NoHandlerDropsSignal(t *testing.T) {
	s := baseScenario("t", "", entryExec(), ProgramSpec{Name: "server", Beh: behNoHandler})
	r := RunScenario(s)
	if !r.SigKilled || r.StopDurationMs != 30000 {
		t.Fatalf("PID1 无处理器应丢弃信号并超时强杀: %+v", r)
	}
}

// 规则：tini 回收过继来的孤儿僵尸
func TestTiniReapsOrphans(t *testing.T) {
	s := baseScenario("t", "", entryInit(false), ProgramSpec{
		Name:       "server",
		Beh:        Behavior{OnTerm: TAGraceful, GraceMs: 1000}, // 不 wait 子进程
		DoubleFork: true, DaemonBeh: behNoHandler,
	})
	r := RunScenario(s)
	if r.MaxZombies > 1 {
		t.Fatalf("tini 应回收僵尸，峰值僵尸不应超过 1，实际 %d", r.MaxZombies)
	}
}

// 规则：应用不 wait 自己的周期任务 → 僵尸持续积累，tini 也管不了
func TestPeriodicZombiesAccumulate(t *testing.T) {
	prog := ProgramSpec{
		Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 1000},
		PeriodicIntervalMs: 1000, PeriodicTaskLifetimeMs: 100, PeriodicTaskName: "hc",
	}
	for _, entry := range []EntrySpec{entryExec(), entryInit(false)} {
		s := baseScenario("t", "", entry, prog)
		s.RunMs = 10000
		r := RunScenario(s)
		if r.MaxZombies < 5 {
			t.Fatalf("10 秒应积累多个僵尸，实际峰值 %d", r.MaxZombies)
		}
		if r.ProjectedFillSec <= 0 {
			t.Fatal("应能外推出进程表撑满时间")
		}
	}
}

// 规则：应用 wait 子进程 → 无僵尸
func TestReapingPreventsZombies(t *testing.T) {
	s := baseScenario("t", "", entryExec(), ProgramSpec{
		Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 1000, ReapsDirect: true},
		PeriodicIntervalMs: 500, PeriodicTaskLifetimeMs: 100, PeriodicTaskName: "hc",
	})
	s.RunMs = 10000
	r := RunScenario(s)
	if r.MaxZombies != 0 {
		t.Fatalf("wait 子进程不应有僵尸，实际 %d", r.MaxZombies)
	}
}

// 规则：脚本后台启动没 wait → 脚本结束 → PID 1 退出 → 容器销毁
func TestScriptBackgroundNoWait(t *testing.T) {
	s := baseScenario("t", "", entryScript(ScriptLine{Op: "background"}),
		ProgramSpec{Name: "server", Beh: behGraceful(2000, true)})
	r := RunScenario(s)
	if len(r.SurvivorsAtKill) == 0 {
		t.Fatal("脚本提前退出应导致应用随命名空间被销毁")
	}
	if r.StopDurationMs > 100 {
		t.Fatalf("容器应立即销毁，实际 %dms", r.StopDurationMs)
	}
}

// 规则：setsid 的守护进程不在进程组里，进程组信号也够不着
func TestDaemonEscapesGroupSignal(t *testing.T) {
	s := baseScenario("t", "", entryExec(), ProgramSpec{
		Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 1000, ReapsDirect: true},
		DoubleFork: true, DaemonBeh: behNoHandler,
	})
	s.SignalToGroup = true
	r := RunScenario(s)
	found := false
	for _, sv := range r.SurvivorsAtKill {
		if len(sv) >= 6 && sv[:6] == "daemon" {
			found = true
		}
	}
	if !found {
		t.Fatalf("守护进程应活到命名空间销毁: %v", r.SurvivorsAtKill)
	}
}

// 仿真与参考实现在整个语料上的一致性（允许个别场景有建模差异，但应很高）
func TestCorpusAgreement(t *testing.T) {
	rep := EvalCorpus()
	if rep.Accuracy < 0.9 {
		for _, c := range rep.Cases {
			if !c.Match {
				t.Logf("不一致: %s sim(forced=%v stop=%d zomb=%v) ref(forced=%v stop=%d zomb=%v)",
					c.Name, c.SimForced, c.SimStopMs, c.SimZombieAccum, c.RefForced, c.RefStopMs, c.RefZombieAccum)
			}
		}
		t.Fatalf("一致率 %.0f%% 低于 90%%", rep.Accuracy*100)
	}
}
