package main

// ---------- 信号 ----------

type Sig string

const (
	SigTerm Sig = "SIGTERM"
	SigKill Sig = "SIGKILL"
	SigInt  Sig = "SIGINT"
	SigHup  Sig = "SIGHUP"
	SigQuit Sig = "SIGQUIT"
)

// ---------- 进程状态 ----------

type ProcState string

const (
	StRunning  ProcState = "running"  // 正常运行
	StGraceful ProcState = "graceful" // 收到停止信号，正在优雅退出
	StZombie   ProcState = "zombie"   // 已退出，父进程未 wait，占着进程表
	StDead     ProcState = "dead"     // 已被回收 / 被强杀清理
)

// ---------- 收到 SIGTERM 时的行为 ----------

type TermAction string

const (
	TANone        TermAction = "none"         // 没注册处理器（非头号进程：默认终止；头号进程：内核丢弃）
	TAGraceful    TermAction = "graceful"     // 注册了处理器：处理完在途请求、刷盘后退出
	TAIgnore      TermAction = "ignore"       // 显式忽略
	TAHandlerStay TermAction = "handler_stay" // 注册了处理器，但处理完不退出
	TAExitNow     TermAction = "exit_now"     // 处理器里直接退出
	TAForwardWait TermAction = "forward_wait" // 脚本 trap / init 进程：转发给子进程并等它们退出
)

// ---------- 进程行为模型 ----------

type Behavior struct {
	OnTerm                  TermAction `json:"on_term"`
	GraceMs                 int64      `json:"grace_ms"`                  // 优雅退出需要的清理时间
	ShutdownSignalsChildren bool       `json:"shutdown_signals_children"` // 优雅退出时是否给子进程发 SIGTERM
	ShutdownSignalGroup     bool       `json:"shutdown_signal_group"`     // 发给整个进程组而不是直接子进程
	ReapsDirect             bool       `json:"reaps_direct"`              // 对自己 fork 的子进程 wait()
	ReapsAll                bool       `json:"reaps_all"`                 // waitpid(-1)：连收养的孤儿也回收（tini 等）
	ForwardsToGroup         bool       `json:"forwards_to_group"`         // init 转发到整个进程组（tini -g）
	ExitWhenChildrenExit    bool       `json:"exit_when_children_exit"`   // 子进程全退后自己也退（脚本末尾 wait / tini）
	Respawn                 bool       `json:"respawn"`                   // 子进程退出后重新拉起（supervisor）
}

// ---------- 进程 ----------

type Proc struct {
	Pid      int       `json:"pid"`
	PPid     int       `json:"ppid"`
	PGid     int       `json:"pgid"`
	Name     string    `json:"name"`
	Kind     string    `json:"kind"` // shell / app / worker / daemon / init / task
	State    ProcState `json:"state"`
	Beh      Behavior  `json:"-"`
	Adopted  bool      `json:"adopted"` // 父进程先死，被头号进程收养的孤儿
	Parent   *Proc     `json:"-"`
	Children []*Proc   `json:"-"`
}

func (p *Proc) label() string { return p.Name + "(pid=" + itoa(p.Pid) + ")" }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// ---------- 事件（仿真内部） ----------

type Event struct {
	T      int64
	Seq    int
	Kind   string // signal / exit / runtime_stop / runtime_kill / periodic
	Pid    int    // 事件属主（periodic 的 spawner、exit 的进程）
	Target int    // signal 的目标
	Sig    Sig
	Src    string // 信号来源描述
	Reason string
}

// ---------- 日志 / 快照（给 UI 和报告用） ----------

type LogEntry struct {
	T     int64  `json:"t"`
	Type  string `json:"type"` // spawn/signal/ignore/state/exit/zombie/reap/reparent/teardown/log/forkfail
	Pid   int    `json:"pid"`
	Name  string `json:"name"`
	Msg   string `json:"msg"`
	Sig   string `json:"sig,omitempty"`
	From  int    `json:"from,omitempty"`  // signal 来源 pid，0 表示容器运行时
	To    int    `json:"to,omitempty"`    // signal 目标 / reparent 的新父进程
	State string `json:"state,omitempty"` // 进程新状态：graceful/zombie/dead
}

type Snapshot struct {
	T        int64 `json:"t"`
	Running  int   `json:"running"`
	Graceful int   `json:"graceful"`
	Zombie   int   `json:"zombie"`
	Total    int   `json:"total"` // 进程表占用（含僵尸）
}

// ---------- 一次推演的结论 ----------

type RunResult struct {
	Scenario         string     `json:"scenario"`
	Desc             string     `json:"desc"`
	StopAtMs         int64      `json:"stop_at_ms"`    // 运行时发出停止信号的时刻
	StopDurationMs   int64      `json:"stop_duration"` // 从停止信号到容器彻底消失
	CleanStop        bool       `json:"clean_stop"`
	SigKilled        bool       `json:"sigkilled"`
	ReachedByTerm    []string   `json:"reached"`   // 谁收到了 SIGTERM
	IgnoredTerm      []string   `json:"ignored"`   // 谁收到但被忽略/丢弃
	SurvivorsAtKill  []string   `json:"survivors"` // 强杀/销毁时还没退的进程
	ZombiesAtEnd     int        `json:"zombies_at_end"`
	MaxZombies       int        `json:"max_zombies"`
	ForkFailures     int        `json:"fork_failures"`
	PidsExhaustedAt  int64      `json:"pids_exhausted_at"`  // 进程表撑满的时刻，-1 表示没撑满
	ProjectedFillSec float64    `json:"projected_fill_sec"` // 按僵尸速率外推撑满秒数，-1 表示不积累
	Log              []LogEntry `json:"log"`
	Snaps            []Snapshot `json:"snaps"`
}
