package main

import "fmt"

// ============================================================
// 测试语料：几十种入口写法 × 程序行为
// 每个场景附带一份用独立规则实现算出来的“真实结果”（见 reference.go），
// 用来检验仿真引擎的判断对不对。
// ============================================================

// ---- 常用程序行为预设 ----

func behGraceful(graceMs int64, signalChildren bool) Behavior {
	return Behavior{OnTerm: TAGraceful, GraceMs: graceMs, ShutdownSignalsChildren: signalChildren, ReapsDirect: true}
}

var (
	behNoHandler   = Behavior{OnTerm: TANone}
	behIgnore      = Behavior{OnTerm: TAIgnore}
	behHandlerStay = Behavior{OnTerm: TAHandlerStay}
	behWorker      = Behavior{OnTerm: TANone} // worker 没注册处理器，默认动作终止
)

// ---- 常用入口预设 ----

func entryExec() EntrySpec { return EntrySpec{Mode: "exec_form"} }
func entryShellSimple() EntrySpec {
	return EntrySpec{Mode: "shell_form", ShellComplex: false}
}
func entryShellComplex() EntrySpec {
	return EntrySpec{Mode: "shell_form", ShellComplex: true}
}
func entryScript(lines ...ScriptLine) EntrySpec {
	return EntrySpec{Mode: "script", Script: lines}
}
func entryInit(groupMode bool) EntrySpec {
	return EntrySpec{Mode: "init", WrapperName: "tini", WrapperGroupMode: groupMode}
}

func baseScenario(name, desc string, entry EntrySpec, prog ProgramSpec) *Scenario {
	return &Scenario{
		Name: name, Desc: desc, Entry: entry, Program: prog,
		StopSignal: SigTerm, StopTimeoutMs: 30000,
		PidsMax: 512, RunMs: 5000,
	}
}

// Corpus 返回全部测试场景
func Corpus() []*Scenario {
	var out []*Scenario
	add := func(s *Scenario) { out = append(out, s) }

	// ========== A 组：同一个程序，九种入口写法 ==========
	progA := ProgramSpec{
		Name: "server", Beh: behGraceful(2000, true),
		Workers: 3, WorkerBeh: behWorker,
	}
	add(baseScenario("A1-exec形式", "exec 形式入口，应用即头号进程，优雅退出 2s",
		entryExec(), progA))
	add(baseScenario("A2-shell形式简单命令", `sh -c "server"：单条简单命令被 exec 优化，应用即头号进程`,
		entryShellSimple(), progA))
	add(baseScenario("A3-shell形式复杂命令", `sh -c "ulimit -n 65536; server"：sh 当头号进程，不转发信号`,
		entryShellComplex(), progA))
	add(baseScenario("A4-脚本exec", "start.sh 里 exec server：应用替换 shell 成为头号进程",
		entryScript(ScriptLine{Op: "exec"}), progA))
	add(baseScenario("A5-脚本前台运行", "start.sh 里直接 server：sh 是头号进程，阻塞等待不转发",
		entryScript(ScriptLine{Op: "run"}), progA))
	add(baseScenario("A6-脚本后台加wait", "start.sh 里 server & + wait：sh 是头号进程，没 trap 不转发",
		entryScript(ScriptLine{Op: "background"}, ScriptLine{Op: "wait"}), progA))
	add(baseScenario("A7-脚本trap转发", "start.sh 里 server & + trap 转发 + wait",
		entryScript(ScriptLine{Op: "background"}, ScriptLine{Op: "trap"}, ScriptLine{Op: "wait"}), progA))
	add(baseScenario("A8-tini", "tini 当头号进程，转发信号给子进程",
		entryInit(false), progA))
	add(baseScenario("A9-tini进程组", "tini -g 当头号进程，信号发给整个进程组",
		entryInit(true), progA))

	// ========== B 组：exec 入口，不同的信号处理方式 ==========
	add(baseScenario("B1-没注册处理器", "应用是头号进程但没注册 SIGTERM 处理器：内核直接丢弃信号",
		entryExec(), ProgramSpec{Name: "server", Beh: behNoHandler}))
	add(baseScenario("B2-显式忽略", "应用显式忽略 SIGTERM",
		entryExec(), ProgramSpec{Name: "server", Beh: behIgnore}))
	add(baseScenario("B3-处理了但不退出", "注册了处理器，记了日志但就是不退出",
		entryExec(), ProgramSpec{Name: "server", Beh: behHandlerStay}))
	add(baseScenario("B4-清理太慢", "优雅退出需要 45s，超过平台 30s 等待",
		entryExec(), ProgramSpec{Name: "server", Beh: behGraceful(45000, true), Workers: 2, WorkerBeh: behWorker}))
	add(baseScenario("B5-退出但不通知worker", "应用优雅退出但不给 worker 发信号，worker 没注册处理器",
		entryExec(), ProgramSpec{Name: "server", Beh: behGraceful(2000, false), Workers: 3, WorkerBeh: behWorker}))
	add(baseScenario("B6-worker也优雅", "应用退出时通知 worker，worker 也优雅退出",
		entryExec(), ProgramSpec{Name: "server", Beh: behGraceful(2000, true), Workers: 3,
			WorkerBeh: Behavior{OnTerm: TAGraceful, GraceMs: 800}}))

	// ========== C 组：孤儿与僵尸 ==========
	progC1 := ProgramSpec{
		Name: "server", Beh: behGraceful(2000, true),
		DoubleFork: true, DaemonBeh: behNoHandler,
	}
	// 注意 progC1 的 Beh.ReapsDirect=true，应用会回收自己 fork 的中间进程
	add(baseScenario("C1-exec加守护进程", "应用 daemonize：中间进程被应用回收，守护进程 setsid 后挂到头号进程名下",
		entryExec(), progC1))

	progC2 := ProgramSpec{
		Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 2000, ShutdownSignalsChildren: true},
		DoubleFork: true, DaemonBeh: behNoHandler,
	}
	add(baseScenario("C2-应用不wait子进程", "应用不 wait()：daemonize 的中间进程变僵尸，留在应用名下",
		entryExec(), progC2))
	add(baseScenario("C3-脚本加守护进程", "脚本入口 + 应用 daemonize 且不 wait：僵尸过继给 shell 头号进程，没人回收",
		entryScript(ScriptLine{Op: "run"}), progC2))
	add(baseScenario("C4-tini加守护进程", "tini 头号进程：应用退出后过继来的僵尸被 tini 回收，但守护进程收不到信号",
		entryInit(false), progC2))

	progC5 := ProgramSpec{
		Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 2000},
		PeriodicIntervalMs: 1000, PeriodicTaskLifetimeMs: 200, PeriodicTaskName: "healthcheck",
	}
	s := baseScenario("C5-周期任务不回收", "应用每秒 fork 健康检查但不 wait：僵尸每秒 +1，进程表缓慢撑满",
		entryExec(), progC5)
	s.RunMs = 30000
	add(s)

	s = baseScenario("C6-tini救不了自家僵尸", "tini 头号进程，但僵尸是应用的亲儿子不是孤儿：tini 管不着，照样积累",
		entryInit(false), progC5)
	s.RunMs = 30000
	add(s)

	progC7 := ProgramSpec{
		Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 2000, ReapsDirect: true},
		PeriodicIntervalMs: 1000, PeriodicTaskLifetimeMs: 200, PeriodicTaskName: "healthcheck",
	}
	s = baseScenario("C7-周期任务有回收", "应用 wait() 自己的子进程：健康检查不产生僵尸",
		entryExec(), progC7)
	s.RunMs = 30000
	add(s)

	s = baseScenario("C8-脚本入口加周期任务", "脚本入口 + 周期任务不回收：僵尸积累 + 停止时强杀，双重问题",
		entryScript(ScriptLine{Op: "run"}), progC5)
	s.RunMs = 30000
	add(s)

	// ========== D 组：supervisor 与脚本意外退出 ==========
	progD := ProgramSpec{
		Name: "supervisor", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 1500, ShutdownSignalsChildren: true, Respawn: true, ReapsDirect: true},
		Workers: 2, WorkerBeh: behWorker,
	}
	add(baseScenario("D1-supervisor", "supervisor 会重新拉起退出的 worker，停止时通知子进程后优雅退出",
		entryExec(), progD))

	progD2 := ProgramSpec{
		Name: "server", Beh: behGraceful(2000, true),
		DoubleFork: true, DaemonBeh: behNoHandler,
	}
	add(baseScenario("D2-脚本后台没wait", "start.sh 把应用 & 到后台就结束：脚本退出 → 头号进程退出 → 整个容器当场销毁",
		entryScript(ScriptLine{Op: "background"}), progA))
	add(baseScenario("D3-守护进程容器秒退", "应用 daemonize 后脚本走到末尾：头号进程退出，守护进程随命名空间被强杀",
		entryScript(ScriptLine{Op: "run"}), progD2))

	// ========== E 组：进程组信号 ==========
	e1 := baseScenario("E1-进程组信号救脚本入口", "sh 是头号进程不转发，但运行时给整个进程组发信号：应用照样收到",
		entryShellComplex(), progA)
	e1.SignalToGroup = true
	add(e1)
	e2 := baseScenario("E2-进程组信号漏掉守护进程", "进程组信号也救不了 setsid 的守护进程：它在新会话里",
		entryExec(), ProgramSpec{
			Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 2000, ReapsDirect: true},
			DoubleFork: true, DaemonBeh: behNoHandler,
		})
	e2.SignalToGroup = true
	add(e2)

	// ========== F 组：组合难题 ==========
	add(baseScenario("F1-tini加应用忽略信号", "tini 再能干也救不了应用自己忽略 SIGTERM",
		entryInit(false), ProgramSpec{Name: "server", Beh: behIgnore}))

	progF2 := ProgramSpec{
		Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 2000, ShutdownSignalsChildren: true},
		Workers: 2, WorkerBeh: behIgnore,
	}
	add(baseScenario("F2-worker忽略信号", "应用通知了 worker，但 worker 忽略 SIGTERM：应用退后 worker 被强杀",
		entryExec(), progF2))

	s = baseScenario("F3-全家桶", "脚本入口 + 忽略信号的 worker + daemonize + 周期任务不回收",
		entryScript(ScriptLine{Op: "run"}),
		ProgramSpec{
			Name: "server", Beh: Behavior{OnTerm: TAGraceful, GraceMs: 2000, ShutdownSignalsChildren: true},
			Workers: 2, WorkerBeh: behIgnore,
			DoubleFork: true, DaemonBeh: behNoHandler,
			PeriodicIntervalMs: 1000, PeriodicTaskLifetimeMs: 200, PeriodicTaskName: "cron-job",
		})
	s.RunMs = 20000
	add(s)

	add(baseScenario("F4-exec形式头号进程不回收", "应用即头号进程，daemonize 的中间进程变僵尸：头号进程自己不 wait 就没人收",
		entryExec(), progC2))

	return out
}

func FindScenario(name string) *Scenario {
	for _, s := range Corpus() {
		if s.Name == name {
			return s
		}
	}
	return nil
}

// ---- 修复方案：对场景做变换 ----

func fixVariants(s *Scenario) map[string]*Scenario {
	out := map[string]*Scenario{}
	cp := *s

	// 1. 换 exec 形式入口：应用直接当头号进程
	e := cp
	e.Name = s.Name + " [修复:exec入口]"
	e.Entry = entryExec()
	out["exec入口"] = &e

	// 2. 加 tini：小头号进程负责转发和回收
	t := cp
	t.Name = s.Name + " [修复:tini]"
	t.Entry = entryInit(false)
	out["tini"] = &t

	// 3. 程序自己注册优雅退出处理器
	h := cp
	h.Name = s.Name + " [修复:注册处理器]"
	if h.Program.Beh.OnTerm == TANone || h.Program.Beh.OnTerm == TAIgnore || h.Program.Beh.OnTerm == TAHandlerStay {
		h.Program.Beh.OnTerm = TAGraceful
		h.Program.Beh.GraceMs = 2000
		h.Program.Beh.ShutdownSignalsChildren = true
	}
	out["注册处理器"] = &h

	// 4. 运行时给整个进程组发信号
	g := cp
	g.Name = s.Name + " [修复:进程组信号]"
	g.SignalToGroup = true
	out["进程组信号"] = &g

	return out
}

func fmtMs(ms int64) string {
	if ms >= 1000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	}
	return fmt.Sprintf("%dms", ms)
}
