package main

import (
	"container/heap"
	"fmt"
	"sort"
)

// ============================================================
// 内核仿真：进程表、信号投递、退出与回收、PID 1 特殊规则
//
// 建模的真实规则：
//  1. 头号进程（PID 1）对没有注册处理器的可捕获信号，内核直接丢弃，
//     不执行默认动作（默认动作是终止）。SIGKILL/SIGSTOP 除外。
//  2. SIGKILL 不可捕获、不可忽略，立即终止，不给清理机会。
//  3. 进程退出后变成僵尸，直到父进程 wait()/waitpid() 回收。
//     shell/普通程序只回收自己 fork 的子进程；tini 这类 init 用
//     waitpid(-1) 连收养的孤儿一起回收。
//  4. 父进程先死，子进程成为孤儿，被“过继”给最近的 subreaper
//     或头号进程。
//  5. 头号进程退出 → 内核销毁整个 PID 命名空间，剩下所有进程
//     全部被强杀（docker stop 超时后的 SIGKILL 也是这个效果）。
//  6. 进程表容量有限（pids.max），僵尸也占名额，满了 fork 失败。
// ============================================================

// ---------- 事件堆 ----------

type evHeap []Event

func (h evHeap) Len() int { return len(h) }
func (h evHeap) Less(i, j int) bool {
	if h[i].T != h[j].T {
		return h[i].T < h[j].T
	}
	return h[i].Seq < h[j].Seq
}
func (h evHeap) Swap(i, j int)       { h[i], h[j] = h[j], h[i] }
func (h *evHeap) Push(x interface{}) { *h = append(*h, x.(Event)) }
func (h *evHeap) Pop() interface{} {
	old := *h
	n := len(old)
	e := old[n-1]
	*h = old[:n-1]
	return e
}

// ---------- 内核 ----------

type Kernel struct {
	now     int64
	ev      evHeap
	seq     int
	procs   map[int]*Proc
	pid1    *Proc
	nextPid int
	pidsMax int

	scenario *Scenario

	log   []LogEntry
	snaps []Snapshot

	tornDown  bool
	stopFired bool
	sigKilled bool

	reached   []string
	ignored   []string
	survivors []string

	forkFailures    int
	pidsExhaustedAt int64
	maxZombies      int
}

func newKernel(s *Scenario) *Kernel {
	k := &Kernel{
		procs:           map[int]*Proc{},
		nextPid:         1,
		pidsMax:         s.PidsMax,
		pidsExhaustedAt: -1,
		scenario:        s,
	}
	heap.Init(&k.ev)
	return k
}

func (k *Kernel) schedule(t int64, e Event) {
	e.T = t
	e.Seq = k.seq
	k.seq++
	heap.Push(&k.ev, e)
}

func (k *Kernel) logf(typ string, p *Proc, msg string) {
	e := LogEntry{T: k.now, Type: typ, Msg: msg}
	if p != nil {
		e.Pid = p.Pid
		e.Name = p.Name
	}
	k.log = append(k.log, e)
}

func (k *Kernel) snapshot() {
	var s Snapshot
	s.T = k.now
	for _, p := range k.procs {
		switch p.State {
		case StRunning:
			s.Running++
			s.Total++
		case StGraceful:
			s.Graceful++
			s.Total++
		case StZombie:
			s.Zombie++
			s.Total++
		}
	}
	if s.Zombie > k.maxZombies {
		k.maxZombies = s.Zombie
	}
	k.snaps = append(k.snaps, s)
}

// ---------- fork ----------

func (k *Kernel) spawn(parent *Proc, name, kind string, beh Behavior, newSession bool) *Proc {
	total := 0
	for _, p := range k.procs {
		if p.State != StDead {
			total++
		}
	}
	if total >= k.pidsMax {
		k.forkFailures++
		if k.pidsExhaustedAt < 0 {
			k.pidsExhaustedAt = k.now
		}
		k.logf("forkfail", parent, fmt.Sprintf("fork 失败：进程表已满（%d/%d，含僵尸进程）", total, k.pidsMax))
		return nil
	}
	p := &Proc{
		Pid:    k.nextPid,
		Name:   name,
		Kind:   kind,
		State:  StRunning,
		Beh:    beh,
		Parent: parent,
	}
	if parent != nil {
		p.PPid = parent.Pid
		p.PGid = parent.PGid
		parent.Children = append(parent.Children, p)
	}
	if newSession {
		p.PGid = p.Pid // setsid：新会话、新进程组
	}
	k.nextPid++
	k.procs[p.Pid] = p
	if parent != nil {
		k.logf("spawn", p, fmt.Sprintf("%s fork 出 %s", parent.label(), p.label()))
		k.log[len(k.log)-1].To = parent.Pid
	} else {
		k.logf("spawn", p, fmt.Sprintf("容器启动，%s 成为头号进程", p.label()))
	}
	k.snapshot()
	return p
}

// ---------- 信号投递 ----------

func (k *Kernel) deliver(p *Proc, sig Sig, src string, srcPid int) {
	if p == nil || p.State == StDead {
		return
	}
	if p.State == StZombie {
		k.logf("ignore", p, fmt.Sprintf("%s 发给 %s 的 %s 被丢弃：目标是僵尸进程", src, p.label(), sig))
		k.log[len(k.log)-1].Sig = string(sig)
		return
	}
	e := LogEntry{T: k.now, Type: "signal", Pid: p.Pid, Name: p.Name, Sig: string(sig), From: srcPid, To: p.Pid,
		Msg: fmt.Sprintf("%s 向 %s 发送 %s", src, p.label(), sig)}
	k.log = append(k.log, e)

	// SIGKILL：不可捕获不可忽略，立即死
	if sig == SigKill {
		k.sigKilled = true
		k.exitProc(p, "收到 SIGKILL，立即终止（没机会清理在途请求和未写完的文件）")
		return
	}

	if sig == SigTerm {
		k.reached = append(k.reached, p.label())
	}

	hasHandler := p.Beh.OnTerm != TANone

	// 规则 1：头号进程对未注册处理器的信号，内核丢弃
	if p == k.pid1 && !hasHandler {
		k.ignored = append(k.ignored, p.label())
		k.logf("ignore", p, fmt.Sprintf("%s 是头号进程且未注册 %s 处理器，内核按规则丢弃该信号（默认动作不生效）", p.label(), sig))
		k.log[len(k.log)-1].Sig = string(sig)
		return
	}

	switch p.Beh.OnTerm {
	case TANone:
		// 非头号进程：默认动作 = 终止
		k.exitProc(p, fmt.Sprintf("未注册 %s 处理器，按默认动作立即终止（在途请求丢失）", sig))
	case TAIgnore:
		k.ignored = append(k.ignored, p.label())
		k.logf("ignore", p, fmt.Sprintf("%s 显式忽略 %s，继续运行", p.label(), sig))
		k.log[len(k.log)-1].Sig = string(sig)
	case TAExitNow:
		k.exitProc(p, fmt.Sprintf("%s 处理器里直接退出", sig))
	case TAHandlerStay:
		k.ignored = append(k.ignored, p.label())
		k.logf("ignore", p, fmt.Sprintf("注册了 %s 处理器，但处理完不退出，进程继续运行", sig))
		k.log[len(k.log)-1].Sig = string(sig)
	case TAGraceful:
		if p.State == StGraceful {
			return
		}
		p.State = StGraceful
		k.logf("state", p, fmt.Sprintf("开始优雅退出：停止接收新请求，处理完在途请求、刷完未写完的文件（需要 %dms）", p.Beh.GraceMs))
		k.log[len(k.log)-1].State = "graceful"
		if p.Beh.ShutdownSignalsChildren {
			if p.Beh.ShutdownSignalGroup {
				k.deliverGroup(p.PGid, SigTerm, p.label()+" 发给整个进程组", p.Pid)
			} else {
				for _, c := range append([]*Proc{}, p.Children...) {
					if c.State == StRunning || c.State == StGraceful {
						k.deliver(c, SigTerm, p.label(), p.Pid)
					}
				}
			}
		}
		k.schedule(k.now+p.Beh.GraceMs, Event{Kind: "exit", Pid: p.Pid, Reason: "清理完成，正常退出"})
		k.snapshot()
	case TAForwardWait:
		// 脚本 trap / tini：转发给子进程（或整个进程组），等子进程退了自己再退
		if p.Beh.ForwardsToGroup {
			k.logf("state", p, fmt.Sprintf("收到 %s，转发给整个进程组并等待", sig))
			k.deliverGroupExcept(p.PGid, sig, p.label()+" 转发", p.Pid, p.Pid)
		} else {
			k.logf("state", p, fmt.Sprintf("收到 %s，转发给子进程并等待", sig))
			n := 0
			for _, c := range append([]*Proc{}, p.Children...) {
				// init/shell 只转发给自己启动的子进程，过继来的孤儿不在转发范围
				if c.Adopted {
					continue
				}
				if c.State == StRunning || c.State == StGraceful {
					k.deliver(c, sig, p.label()+" 转发", p.Pid)
					n++
				}
			}
			if n == 0 {
				k.exitProc(p, "没有存活子进程，直接退出")
			}
		}
	}
}

func (k *Kernel) deliverGroup(pgid int, sig Sig, src string, srcPid int) {
	k.deliverGroupExcept(pgid, sig, src, srcPid, -1)
}

func (k *Kernel) deliverGroupExcept(pgid int, sig Sig, src string, srcPid int, exceptPid int) {
	var targets []*Proc
	for _, p := range k.procs {
		if p.Pid == exceptPid {
			continue
		}
		if p.PGid == pgid && (p.State == StRunning || p.State == StGraceful) {
			targets = append(targets, p)
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Pid < targets[j].Pid })
	for _, p := range targets {
		k.deliver(p, sig, src, srcPid)
	}
}

// ---------- 退出与回收 ----------

// 找到 p 死后子进程的新父进程：最近的 subreaper 祖先，否则头号进程
func (k *Kernel) reaperFor(p *Proc) *Proc {
	for cur := p.Parent; cur != nil; cur = cur.Parent {
		if cur.Beh.ReapsAll {
			return cur
		}
	}
	return k.pid1
}

func (k *Kernel) exitProc(p *Proc, reason string) {
	if p.State == StDead || p.State == StZombie {
		return
	}
	k.logf("exit", p, fmt.Sprintf("%s 退出：%s", p.label(), reason))
	k.log[len(k.log)-1].State = "zombie"

	// 规则 4：子进程成为孤儿，过继给 subreaper / 头号进程
	// （头号进程自己退出时整个命名空间马上销毁，不需要过继）
	if p != k.pid1 {
		for _, c := range append([]*Proc{}, p.Children...) {
			newParent := k.reaperFor(p)
			if newParent == p || newParent == nil {
				newParent = k.pid1
			}
			removeChild(p, c)
			c.Parent = newParent
			c.PPid = newParent.Pid
			c.Adopted = true
			newParent.Children = append(newParent.Children, c)
			k.log = append(k.log, LogEntry{T: k.now, Type: "reparent", Pid: c.Pid, Name: c.Name, To: newParent.Pid,
				Msg: fmt.Sprintf("父进程先死，%s 成为孤儿，被过继到 %s 名下", c.label(), newParent.label())})
			// 过继来的僵尸，新父进程是 init 的话立刻回收
			if c.State == StZombie && newParent.Beh.ReapsAll {
				k.reap(newParent, c)
			}
		}
	}

	p.State = StZombie

	// 规则 3：父进程回收 or 变僵尸
	par := p.Parent
	if par != nil && par.State != StDead {
		switch {
		case par.Beh.ReapsAll:
			k.reap(par, p)
		case par.Beh.ReapsDirect && !p.Adopted:
			k.reap(par, p)
		default:
			k.logf("zombie", p, fmt.Sprintf("%s 从不 wait()，%s 变成僵尸进程，一直占着进程表", par.label(), p.label()))
		}
	}

	// supervisor：子进程死了重新拉起
	if par != nil && par.Beh.Respawn && par.State == StRunning && p.Kind == "worker" && !k.stopFired {
		k.logf("log", par, fmt.Sprintf("%s 检测到 %s 退出，重新拉起", par.label(), p.label()))
		k.spawn(par, p.Name, "worker", p.Beh, false)
	}

	// 等待子进程的 shell / tini：子进程全退后自己退出
	k.checkWaiters()

	if p == k.pid1 {
		k.teardown()
	}
	k.snapshot()
}

func (k *Kernel) reap(reaper, p *Proc) {
	if p.State != StZombie {
		return
	}
	p.State = StDead
	removeChild(reaper, p)
	k.logf("reap", p, fmt.Sprintf("%s wait() 回收了 %s", reaper.label(), p.label()))
	k.log[len(k.log)-1].State = "dead"
}

func (k *Kernel) checkWaiters() {
	for _, p := range k.procs {
		if p.State != StRunning && p.State != StGraceful {
			continue
		}
		if !p.Beh.ExitWhenChildrenExit && p.Beh.OnTerm != TAForwardWait {
			continue
		}
		if p.Beh.OnTerm == TAForwardWait && !k.stopFired && p != k.pid1 {
			// trap 转发的 shell 只有在收到停止信号后才等死
		}
		live := 0
		for _, c := range p.Children {
			// 只等自己启动的子进程：tini 在亲儿子退出后就退出，
			// 不会为收养的孤儿守门；shell 的 wait 同理
			if c.Adopted {
				continue
			}
			if c.State == StRunning || c.State == StGraceful {
				live++
			}
		}
		if live == 0 && len(p.Children) >= 0 {
			// 仅当它曾经有过子进程或显式标记时才触发
			if p.Beh.ExitWhenChildrenExit || p.Beh.OnTerm == TAForwardWait {
				k.exitProc(p, "子进程全部退出，随之退出")
			}
		}
	}
}

// 规则 5：头号进程退出 → 命名空间销毁，剩下的全部强杀
func (k *Kernel) teardown() {
	if k.tornDown {
		return
	}
	k.tornDown = true
	k.logf("teardown", k.pid1, "头号进程已退出，内核销毁整个 PID 命名空间")
	var rest []*Proc
	for _, p := range k.procs {
		if p.State == StRunning || p.State == StGraceful {
			rest = append(rest, p)
		}
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].Pid < rest[j].Pid })
	for _, p := range rest {
		k.survivors = append(k.survivors, p.label())
		p.State = StDead
		k.logf("state", p, fmt.Sprintf("%s 还没来得及退出，随命名空间一起被强杀", p.label()))
		k.log[len(k.log)-1].State = "dead"
	}
	// 命名空间销毁，残留僵尸也一起消失（进程表名额释放）
	for _, p := range k.procs {
		if p.State == StZombie {
			p.State = StDead
		}
	}
	k.snapshot()
}

// ---------- 周期性任务（健康检查、cron 等短命子进程） ----------

func (k *Kernel) spawnPeriodic(spawnerPid int) {
	spawner := k.procs[spawnerPid]
	if spawner == nil || spawner.State == StDead || spawner.State == StZombie || k.tornDown {
		return
	}
	s := k.scenario
	task := k.spawn(spawner, s.Program.PeriodicTaskName, "task", Behavior{OnTerm: TANone}, false)
	if task != nil {
		k.schedule(k.now+s.Program.PeriodicTaskLifetimeMs, Event{Kind: "exit", Pid: task.Pid, Reason: "任务执行完毕"})
	}
	k.schedule(k.now+s.Program.PeriodicIntervalMs, Event{Kind: "periodic", Pid: spawnerPid})
}

// ---------- 主循环 ----------

func (k *Kernel) run() {
	for len(k.ev) > 0 && !k.tornDown {
		e := heap.Pop(&k.ev).(Event)
		k.now = e.T
		switch e.Kind {
		case "signal":
			k.deliver(k.procs[e.Target], e.Sig, e.Src, 0)
		case "exit":
			if p := k.procs[e.Pid]; p != nil {
				k.exitProc(p, e.Reason)
			}
		case "periodic":
			k.spawnPeriodic(e.Pid)
		case "runtime_stop":
			k.stopFired = true
			s := k.scenario
			k.logf("log", nil, fmt.Sprintf("—— 平台停止容器：先发 %s，等 %dms，没退干净就 SIGKILL ——", s.StopSignal, s.StopTimeoutMs))
			if s.SignalToGroup {
				k.deliverGroup(k.pid1.PGid, s.StopSignal, "容器运行时（发给整个进程组）", 0)
			} else {
				k.deliver(k.pid1, s.StopSignal, "容器运行时", 0)
			}
			k.schedule(k.now+s.StopTimeoutMs, Event{Kind: "runtime_kill"})
		case "runtime_kill":
			if k.pid1.State == StRunning || k.pid1.State == StGraceful {
				k.logf("log", k.pid1, fmt.Sprintf("等待 %dms 超时，头号进程还没退，运行时 SIGKILL 强杀", k.scenario.StopTimeoutMs))
				k.deliver(k.pid1, SigKill, "容器运行时", 0)
			}
		}
	}
}

func removeChild(parent, c *Proc) {
	for i, x := range parent.Children {
		if x == c {
			parent.Children = append(parent.Children[:i], parent.Children[i+1:]...)
			return
		}
	}
}

// ---------- 跑完整场推演 ----------

func RunScenario(s *Scenario) *RunResult {
	k := BuildKernel(s)
	k.run()

	r := &RunResult{
		Scenario:        s.Name,
		Desc:            s.Desc,
		StopAtMs:        s.RunMs,
		SigKilled:       k.sigKilled,
		ReachedByTerm:   k.reached,
		IgnoredTerm:     k.ignored,
		SurvivorsAtKill: k.survivors,
		MaxZombies:      k.maxZombies,
		ForkFailures:    k.forkFailures,
		PidsExhaustedAt: k.pidsExhaustedAt,
		Log:             k.log,
		Snaps:           k.snaps,
	}
	r.CleanStop = !k.sigKilled && len(k.survivors) == 0
	// 停止耗时：从停止信号到命名空间销毁
	r.StopDurationMs = k.now - s.RunMs
	if r.StopDurationMs < 0 {
		r.StopDurationMs = 0
	}
	// 结尾还躺着的僵尸
	for _, p := range k.procs {
		if p.State == StZombie {
			r.ZombiesAtEnd++
		}
	}
	// 僵尸积累速率 → 外推撑满进程表的时间
	// 看稳定运行阶段后半段的斜率：还在涨才算积累（一次性僵尸是个台阶，后半段是平的）
	r.ProjectedFillSec = -1
	var mid, last *Snapshot
	for i := range k.snaps {
		snp := &k.snaps[i]
		if snp.T > s.RunMs {
			break
		}
		if snp.T >= s.RunMs/2 {
			if mid == nil {
				mid = snp
			}
			last = snp
		}
	}
	if mid != nil && last != nil && last.T > mid.T {
		dt := float64(last.T-mid.T) / 1000.0
		dz := float64(last.Zombie - mid.Zombie)
		if dt > 0 && dz > 0 {
			rate := dz / dt
			remaining := float64(s.PidsMax - last.Total)
			if remaining < 0 {
				remaining = 0
			}
			r.ProjectedFillSec = float64(last.T)/1000.0 + remaining/rate
		}
	}
	return r
}
