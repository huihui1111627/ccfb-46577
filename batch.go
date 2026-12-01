package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ============================================================
// 批量诊断：读一批服务的镜像入口配置 + 启动脚本，
// 判断哪些会被强杀、哪些会积累孤儿进程，并说明原因。
// ============================================================

type ImageConfig struct {
	Entrypoint []string `json:"entrypoint"` // 镜像 ENTRYPOINT（exec 形式）
	Cmd        []string `json:"cmd"`
	ShellForm  bool     `json:"shell_form"` // CMD 是 shell 形式（无 JSON 数组）
	App        AppConf  `json:"app"`
}

type AppConf struct {
	OnTerm     string `json:"on_term"` // none / graceful / ignore / handler_stay
	GraceMs    int64  `json:"grace_ms"`
	Workers    int    `json:"workers"`
	Reaps      bool   `json:"reaps"` // 应用是否 wait 自己的子进程
	DoubleFork bool   `json:"double_fork"`
	PeriodicMs int64  `json:"periodic_ms"` // 周期性短命子进程间隔，0 表示没有
}

type Diagnosis struct {
	Service     string   `json:"service"`
	SigKillRisk bool     `json:"sigkill_risk"`
	OrphanRisk  bool     `json:"orphan_risk"`
	Reasons     []string `json:"reasons"`
}

// 把镜像配置 + 启动脚本翻译成一个场景，复用推演引擎
func configToScenario(name string, cfg ImageConfig, script []ScriptLine) *Scenario {
	beh := Behavior{ReapsDirect: cfg.App.Reaps}
	switch cfg.App.OnTerm {
	case "graceful":
		beh.OnTerm = TAGraceful
		beh.GraceMs = cfg.App.GraceMs
		beh.ShutdownSignalsChildren = true
	case "ignore":
		beh.OnTerm = TAIgnore
	case "handler_stay":
		beh.OnTerm = TAHandlerStay
	default:
		beh.OnTerm = TANone
	}
	prog := ProgramSpec{
		Name: "app", Beh: beh,
		Workers: cfg.App.Workers, WorkerBeh: behWorker,
		DoubleFork: cfg.App.DoubleFork, DaemonBeh: behNoHandler,
	}
	if cfg.App.PeriodicMs > 0 {
		prog.PeriodicIntervalMs = cfg.App.PeriodicMs
		prog.PeriodicTaskLifetimeMs = 200
		prog.PeriodicTaskName = "task"
	}

	var entry EntrySpec
	joined := strings.Join(cfg.Entrypoint, " ")
	switch {
	case len(cfg.Entrypoint) > 0 && (strings.Contains(joined, "tini") || strings.Contains(joined, "dumb-init")):
		entry = entryInit(strings.Contains(joined, "-g"))
	case cfg.ShellForm:
		// shell 形式：单条简单命令会被 sh 的 exec 优化掉，复杂命令则 shell 留下当头号进程
		joinedCmd := strings.Join(cfg.Cmd, " ")
		simple := len(cfg.Cmd) > 0 && !strings.ContainsAny(joinedCmd, ";|&<>$`")
		entry = EntrySpec{Mode: "shell_form", ShellComplex: !simple}
	case len(script) > 0:
		entry = EntrySpec{Mode: "script", Script: script}
	case len(cfg.Entrypoint) > 0:
		entry = entryExec()
	default:
		entry = entryExec()
	}

	s := baseScenario(name, "", entry, prog)
	if cfg.App.PeriodicMs > 0 {
		s.RunMs = 30000
	}
	return s
}

// 极简 shell 脚本分析：识别 exec / 后台 & / trap / wait
func parseScript(content string) []ScriptLine {
	var lines []ScriptLine
	for _, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "exec "):
			lines = append(lines, ScriptLine{Op: "exec"})
		case strings.HasPrefix(line, "trap "):
			lines = append(lines, ScriptLine{Op: "trap"})
		case line == "wait" || strings.HasPrefix(line, "wait "):
			lines = append(lines, ScriptLine{Op: "wait"})
		case strings.HasSuffix(line, "&"):
			lines = append(lines, ScriptLine{Op: "background"})
		default:
			// 其他命令里找可执行程序行：当作前台运行
			fields := strings.Fields(line)
			if len(fields) > 0 && !strings.Contains(fields[0], "=") {
				lines = append(lines, ScriptLine{Op: "run"})
			}
		}
	}
	return lines
}

func DiagnoseDir(dir string) ([]Diagnosis, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []Diagnosis
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		svcDir := filepath.Join(dir, e.Name())
		cfgBytes, err := os.ReadFile(filepath.Join(svcDir, "entrypoint.json"))
		if err != nil {
			continue
		}
		var cfg ImageConfig
		if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		var script []ScriptLine
		if sh, err := os.ReadFile(filepath.Join(svcDir, "start.sh")); err == nil {
			script = parseScript(string(sh))
		}
		out = append(out, DiagnoseService(e.Name(), cfg, script))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Service < out[j].Service })
	return out, nil
}

func DiagnoseService(name string, cfg ImageConfig, script []ScriptLine) Diagnosis {
	s := configToScenario(name, cfg, script)
	sim := RunScenario(s)
	exp := ReferenceOutcome(s)

	d := Diagnosis{Service: name}
	d.SigKillRisk = forcedOf(sim)
	d.OrphanRisk = zombieAccumOf(sim) || sim.MaxZombies > 0

	// 用参考实现的原因 + 结构特征生成说明
	f := analyzeEntry(s.Entry)
	if d.SigKillRisk {
		switch {
		case f.pid1ExitsEarly:
			d.Reasons = append(d.Reasons, "启动脚本把应用放后台就结束：脚本一退出，头号进程退出，整个容器当场销毁")
		case !exp.ReachedApp && !f.appIsPid1:
			d.Reasons = append(d.Reasons, "入口让 shell 当了头号进程且不转发信号：应用永远收不到 SIGTERM，30s 后被强杀")
		case cfg.App.OnTerm == "none" && f.appIsPid1:
			d.Reasons = append(d.Reasons, "应用是头号进程但没注册 SIGTERM 处理器：内核按规则丢弃信号，30s 后被强杀")
		case cfg.App.OnTerm == "ignore" || cfg.App.OnTerm == "handler_stay":
			d.Reasons = append(d.Reasons, "应用忽略 SIGTERM（或处理了不退出）：只能等强杀")
		case cfg.App.GraceMs > 30000:
			d.Reasons = append(d.Reasons, fmt.Sprintf("优雅退出需要 %s，超过平台 30s 等待", fmtMs(cfg.App.GraceMs)))
		default:
			d.Reasons = append(d.Reasons, "停止时有进程没退干净，随命名空间被强杀")
		}
	}
	if zombieAccumOf(sim) {
		d.Reasons = append(d.Reasons,
			fmt.Sprintf("应用每 %s fork 短命子进程却从不 wait：僵尸持续积累，预计 %.1f 小时撑满进程表",
				fmtMs(cfg.App.PeriodicMs), sim.ProjectedFillSec/3600))
	} else if sim.MaxZombies > 0 {
		d.Reasons = append(d.Reasons, "存在没被回收的僵尸进程（如 daemonize 的中间进程），数量少但一直占着进程表")
	}
	if cfg.App.DoubleFork {
		daemonKilled := false
		for _, sv := range sim.SurvivorsAtKill {
			if strings.HasPrefix(sv, "daemon") {
				daemonKilled = true
			}
		}
		if daemonKilled {
			d.SigKillRisk = true
			d.Reasons = append(d.Reasons, "应用 daemonize：守护进程 setsid 后收不到停止信号，容器销毁时被强杀")
		} else {
			d.Reasons = append(d.Reasons, "应用 daemonize：守护进程过继到头号进程名下，停止时被当作子进程一并通知（依赖应用自己转发，较脆弱）")
		}
	}
	if len(d.Reasons) == 0 {
		d.Reasons = append(d.Reasons, "入口和信号处理都没问题：能收到信号、能优雅退出、不产生僵尸")
	}
	return d
}

func PrintDiagnosis(ds []Diagnosis) {
	fmt.Println("================ 批量诊断 ================")
	for _, d := range ds {
		kill, orphan := "安全", "干净"
		if d.SigKillRisk {
			kill = "会被强杀"
		}
		if d.OrphanRisk {
			orphan = "积累孤儿/僵尸"
		}
		fmt.Printf("\n■ %s  [%s | %s]\n", d.Service, kill, orphan)
		for _, r := range d.Reasons {
			fmt.Printf("    - %s\n", r)
		}
	}
	fmt.Println()
}
