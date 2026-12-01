package main

// ============================================================
// 场景定义：入口写法 + 程序行为 + 运行时参数 → 初始进程树
// ============================================================

type ScriptLine struct {
	Op  string `json:"op"`  // exec / run / background / trap / wait / end
	Arg string `json:"arg"` // 程序名
}

type EntrySpec struct {
	Mode string `json:"mode"` // exec_form / shell_form / script / init
	// shell_form：命令是否复杂。sh -c "单条简单命令" 时 dash/bash 会直接 exec
	// 优化掉 shell 自己；带重定向、分号、管道等则 shell 留下来当头号进程。
	ShellComplex bool         `json:"shell_complex"`
	Script       []ScriptLine `json:"script"`
	// init 模式：tini / dumb-init 这类小头号进程
	WrapperName      string `json:"wrapper_name"`
	WrapperGroupMode bool   `json:"wrapper_group_mode"` // tini -g：转发到整个进程组
}

type ProgramSpec struct {
	Name string   `json:"name"`
	Beh  Behavior `json:"beh"`

	Workers   int      `json:"workers"` // 启动时 fork 的 worker 子进程
	WorkerBeh Behavior `json:"worker_beh"`

	DoubleFork bool     `json:"double_fork"` // 启动时 fork 中间进程再 fork 守护进程（daemonize）
	DaemonBeh  Behavior `json:"daemon_beh"`

	// 周期性短命子进程（健康检查、cron 任务）：僵尸积累的来源
	PeriodicIntervalMs     int64  `json:"periodic_interval_ms"` // 0 = 没有
	PeriodicTaskLifetimeMs int64  `json:"periodic_task_lifetime_ms"`
	PeriodicTaskName       string `json:"periodic_task_name"`
}

type Scenario struct {
	Name          string      `json:"name"`
	Desc          string      `json:"desc"`
	Entry         EntrySpec   `json:"entry"`
	Program       ProgramSpec `json:"program"`
	StopSignal    Sig         `json:"stop_signal"`
	StopTimeoutMs int64       `json:"stop_timeout_ms"` // 平台等待时间，超时 SIGKILL
	SignalToGroup bool        `json:"signal_to_group"` // 运行时给整个进程组发信号
	PidsMax       int         `json:"pids_max"`        // 进程表容量（pids.max）
	RunMs         int64       `json:"run_ms"`          // 先稳定运行多久再发停止信号
}

// ---------- 由场景构建初始进程树 ----------

func BuildKernel(s *Scenario) *Kernel {
	k := newKernel(s)
	appBeh := s.Program.Beh

	var pid1 *Proc
	var app *Proc

	switch s.Entry.Mode {
	case "exec_form":
		// CMD ["./server"]：应用直接是头号进程
		pid1 = k.spawn(nil, s.Program.Name, "app", appBeh, false)
		app = pid1
		k.logf("log", pid1, "exec 形式入口：应用直接成为头号进程，信号直达")

	case "shell_form":
		if !s.Entry.ShellComplex {
			// sh -c "server"：dash/bash 对单条简单命令做 exec 优化
			pid1 = k.spawn(nil, s.Program.Name, "app", appBeh, false)
			app = pid1
			k.logf("log", pid1, "shell 形式但命令简单：shell 被 exec 优化掉，应用成为头号进程")
		} else {
			// sh -c "ulimit -n 65536; server"：shell 留下来当头号进程
			pid1 = k.spawn(nil, "sh", "shell", Behavior{OnTerm: TANone, ReapsDirect: true, ExitWhenChildrenExit: true}, false)
			k.logf("log", pid1, "shell 形式且命令复杂：sh 成为头号进程，应用只是它的子进程")
			app = k.spawn(pid1, s.Program.Name, "app", appBeh, false)
		}

	case "script":
		// 入口是一个启动脚本，sh 是头号进程，逐行执行
		pid1 = k.spawn(nil, "sh(start.sh)", "shell", Behavior{OnTerm: TANone, ReapsDirect: true}, false)
		app = k.runScript(pid1, s)

	case "init":
		// tini / dumb-init 当头号进程：转发信号 + waitpid(-1) 回收一切
		wname := s.Entry.WrapperName
		if wname == "" {
			wname = "tini"
		}
		pid1 = k.spawn(nil, wname, "init", Behavior{
			OnTerm:               TAForwardWait,
			ReapsAll:             true,
			ExitWhenChildrenExit: true,
			ForwardsToGroup:      s.Entry.WrapperGroupMode,
		}, false)
		k.logf("log", pid1, wname+" 作为头号进程：负责转发信号、回收所有孤儿和僵尸")
		app = k.spawn(pid1, s.Program.Name, "app", appBeh, false)
	}

	if app == nil { // 脚本里没有任何应用（例如纯后台脚本），兜底
		app = pid1
	}
	k.pid1 = pid1

	// worker 子进程
	for i := 0; i < s.Program.Workers; i++ {
		k.spawn(app, "worker", "worker", s.Program.WorkerBeh, false)
	}

	// daemonize：fork 中间进程 → setsid → fork 守护进程 → 中间进程退出
	if s.Program.DoubleFork {
		mid := k.spawn(app, "daemonize", "task", Behavior{OnTerm: TANone}, false)
		if mid != nil {
			k.spawn(mid, "daemon", "daemon", s.Program.DaemonBeh, true)
			k.logf("log", mid, "守护进程 setsid 脱离原进程组，中间进程随即退出")
			k.schedule(1, Event{Kind: "exit", Pid: mid.Pid, Reason: "daemonize 完成，父进程退出"})
		}
	}

	// 周期性短命子进程
	if s.Program.PeriodicIntervalMs > 0 && app != nil {
		k.schedule(s.Program.PeriodicIntervalMs, Event{Kind: "periodic", Pid: app.Pid})
	}

	// 脚本执行完自然结束（background 没跟 wait 的情况）
	if s.Entry.Mode == "script" && pid1.State == StRunning && !pid1.Beh.ExitWhenChildrenExit && pid1.Beh.OnTerm != TAForwardWait {
		hasWait := false
		for _, ln := range s.Entry.Script {
			if ln.Op == "wait" || ln.Op == "run" || ln.Op == "exec" {
				hasWait = true
			}
		}
		if !hasWait {
			k.schedule(2, Event{Kind: "exit", Pid: pid1.Pid, Reason: "启动脚本执行完毕，shell 退出"})
		}
	}

	// 到点发停止信号
	k.schedule(s.RunMs, Event{Kind: "runtime_stop"})
	return k
}

func (k *Kernel) runScript(shell *Proc, s *Scenario) *Proc {
	var app *Proc
	for _, ln := range s.Entry.Script {
		switch ln.Op {
		case "exec":
			// exec 用应用替换 shell 自己：应用变成头号进程
			name := ln.Arg
			if name == "" {
				name = s.Program.Name
			}
			shell.Name = name
			shell.Kind = "app"
			shell.Beh = s.Program.Beh
			app = shell
			k.logf("log", shell, "脚本执行 exec：应用替换 shell，成为头号进程")
		case "run":
			// 前台运行：shell fork 后阻塞等待，脚本末尾即结束
			name := ln.Arg
			if name == "" {
				name = s.Program.Name
			}
			app = k.spawn(shell, name, "app", s.Program.Beh, false)
			shell.Beh.ExitWhenChildrenExit = true
			k.logf("log", shell, "脚本前台启动应用，shell 阻塞等待（期间不转发任何信号）")
		case "background":
			name := ln.Arg
			if name == "" {
				name = s.Program.Name
			}
			app = k.spawn(shell, name, "app", s.Program.Beh, false)
			k.logf("log", shell, "脚本把应用放到后台（&）")
		case "trap":
			shell.Beh.OnTerm = TAForwardWait
			shell.Beh.ExitWhenChildrenExit = true
			k.logf("log", shell, "脚本注册了 trap：收到信号会转发给子进程")
		case "wait":
			shell.Beh.ExitWhenChildrenExit = true
			k.logf("log", shell, "脚本执行 wait，等待后台子进程")
		}
	}
	return app
}
