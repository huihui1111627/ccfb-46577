package main

// ============================================================
// 参考实现（标准答案）：不跑事件仿真，直接按 Linux 规则逐条推理。
// 与 kernel.go 的事件驱动引擎是两套独立代码路径，用来互相校验：
// 两边对上的比例就是“判断和真实结果对上的比例”。
//
// 依据的规则（与真实 Linux 一致）：
//  R1  PID 1 对未注册处理器的可捕获信号，内核丢弃，默认动作不生效
//  R2  SIGKILL 不可捕获，立即终止
//  R3  僵尸一直占进程表，直到父进程 wait；shell/普通程序只 wait
//      自己 fork 的子进程，收养的孤儿只有 init(subreaper) 会收
//  R4  父进程先死，子进程过继给最近的 subreaper 或 PID 1
//  R5  PID 1 死 → 整个 PID 命名空间销毁，幸存者全部强杀
//  R6  运行时只把停止信号发给 PID 1（或指定进程组），不会逐个发
// ============================================================

type Expected struct {
	SigKilled    bool     // 会不会被强杀
	StopMs       int64    // 从停止信号到容器消失耗时（被强杀 = 超时时间）
	ReachedApp   bool     // SIGTERM 有没有到达应用
	ZombieAccum  bool     // 僵尸是否随时间无限积累
	OneShotZomb  int      // 一次性僵尸（daemonize 中间进程等）
	SurvivorKind []string // 强杀/销毁时还没退的进程类别
	Reason       string   // 一句话原因
}

// entryFacts 从入口写法推出：头号进程是谁、信号能不能到应用
type entryFacts struct {
	appIsPid1      bool
	shellForwards  bool // 脚本里有 trap 转发
	initPresent    bool // 有 tini 类小头号进程
	pid1ExitsEarly bool // 脚本执行完直接结束（background 无 wait / daemonize 后脚本结束）
}

func analyzeEntry(e EntrySpec) entryFacts {
	var f entryFacts
	switch e.Mode {
	case "exec_form":
		f.appIsPid1 = true
	case "shell_form":
		f.appIsPid1 = !e.ShellComplex // 简单命令被 exec 优化
	case "init":
		f.initPresent = true
	case "script":
		hasWait := false
		hasBg := false
		for _, ln := range e.Script {
			switch ln.Op {
			case "exec":
				f.appIsPid1 = true
			case "trap":
				f.shellForwards = true
			case "run":
				hasWait = true
			case "wait":
				hasWait = true
			case "background":
				hasBg = true
			}
		}
		// 脚本把应用放后台却没 wait：脚本结束 → PID 1 退出 → 容器销毁
		if hasBg && !hasWait {
			f.pid1ExitsEarly = true
		}
	}
	return f
}

func ReferenceOutcome(s *Scenario) Expected {
	var exp Expected
	f := analyzeEntry(s.Entry)
	beh := s.Program.Beh

	// ---- 头号进程提前退出的情况：容器根本活不到停止信号 ----
	if f.pid1ExitsEarly {
		exp.SigKilled = true
		exp.StopMs = 0
		exp.ReachedApp = false
		exp.SurvivorKind = append(exp.SurvivorKind, "app")
		if s.Program.DoubleFork {
			exp.SurvivorKind = append(exp.SurvivorKind, "daemon")
		}
		exp.Reason = "启动脚本执行完就结束，头号进程退出，整个容器当场销毁"
		return exp
	}

	// ---- R6：SIGTERM 能不能到应用 ----
	reached := f.appIsPid1 || f.shellForwards || f.initPresent || s.SignalToGroup
	exp.ReachedApp = reached

	// ---- 应用收到信号后的结局 ----
	switch {
	case !reached:
		// 信号根本到不了应用：等到超时强杀
		exp.SigKilled = true
		exp.StopMs = s.StopTimeoutMs
		exp.SurvivorKind = append(exp.SurvivorKind, "app")
		exp.Reason = "头号进程（shell）不转发信号，应用永远收不到 SIGTERM"
	case beh.OnTerm == TANone:
		if f.appIsPid1 {
			// R1：头号进程没注册处理器 → 内核丢弃 → 超时强杀
			exp.SigKilled = true
			exp.StopMs = s.StopTimeoutMs
			exp.SurvivorKind = append(exp.SurvivorKind, "app")
			exp.Reason = "应用是头号进程但没注册处理器，内核按规则丢弃 SIGTERM"
		} else {
			// 非头号进程：默认动作立即终止
			exp.StopMs = 0
			exp.Reason = "应用没注册处理器，按默认动作立即终止（在途请求丢失）"
		}
	case beh.OnTerm == TAIgnore || beh.OnTerm == TAHandlerStay:
		exp.SigKilled = true
		exp.StopMs = s.StopTimeoutMs
		exp.SurvivorKind = append(exp.SurvivorKind, "app")
		exp.Reason = "应用忽略 SIGTERM（或处理了但不退出），只能等强杀"
	case beh.OnTerm == TAGraceful:
		if beh.GraceMs > s.StopTimeoutMs {
			exp.SigKilled = true
			exp.StopMs = s.StopTimeoutMs
			exp.SurvivorKind = append(exp.SurvivorKind, "app")
			exp.Reason = "优雅退出耗时超过平台等待时间，清到一半被强杀"
		} else {
			exp.StopMs = beh.GraceMs
			exp.Reason = "应用优雅退出"
		}
	case beh.OnTerm == TAExitNow:
		exp.StopMs = 0
		exp.Reason = "应用收到信号立即退出"
	}

	// ---- worker 的命运 ----
	workerNotified := reached && beh.OnTerm == TAGraceful && beh.ShutdownSignalsChildren
	workerDies := s.Program.Workers > 0 &&
		(workerNotified && s.Program.WorkerBeh.OnTerm == TANone) // 默认动作终止
	if s.Program.Workers > 0 && !workerDies && !exp.SigKilled {
		// 应用退了但 worker 没收到信号 / 忽略信号 → 随命名空间销毁
		if !(workerNotified && s.Program.WorkerBeh.OnTerm == TAGraceful) {
			exp.SurvivorKind = append(exp.SurvivorKind, "worker")
		}
	}

	// ---- 守护进程：setsid 之后在新会话，进程组信号够不着 ----
	// 唯一的例外：应用是头号进程、守护进程被过继到它名下、且它退出时
	// 逐个通知子进程（不是发进程组）——守护进程会作为“子进程”被通知到
	if s.Program.DoubleFork {
		daemonReached := f.appIsPid1 && reached && beh.OnTerm == TAGraceful &&
			beh.ShutdownSignalsChildren && !beh.ShutdownSignalGroup &&
			s.Program.DaemonBeh.OnTerm == TANone
		if !daemonReached {
			exp.SurvivorKind = append(exp.SurvivorKind, "daemon")
		}
		// daemonize 的中间进程：父进程（应用）不 wait → 一次性僵尸
		if !beh.ReapsDirect {
			exp.OneShotZomb++
		}
	}

	// ---- 周期性短命子进程：僵尸积累（R3）----
	// 注意：僵尸是应用的亲儿子，tini 也管不着，只有应用自己 wait 才行
	if s.Program.PeriodicIntervalMs > 0 && !beh.ReapsDirect {
		exp.ZombieAccum = true
	}

	// ---- 有进程没退干净就算不上 clean；SigKilled 已涵盖超时强杀 ----
	if len(exp.SurvivorKind) > 0 && !exp.SigKilled {
		// 头号进程正常退了，但命名空间销毁时还有幸存者 → 等同被强杀
		exp.SigKilled = true
		if exp.Reason == "应用优雅退出" {
			exp.Reason = "应用优雅退出，但还有进程没退干净，随命名空间被强杀"
		}
	}
	return exp
}
