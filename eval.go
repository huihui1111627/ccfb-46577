package main

import "fmt"

// ============================================================
// 评估：跑整个语料，仿真结果对照参考实现（真实结果），
// 并和“统一把等待时间调长”的做法比较。
// ============================================================

type CaseReport struct {
	Name           string `json:"name"`
	SimForced      bool   `json:"sim_forced"` // 仿真：被强杀（或有进程没退干净被销毁）
	RefForced      bool   `json:"ref_forced"` // 真实结果
	SimStopMs      int64  `json:"sim_stop_ms"`
	RefStopMs      int64  `json:"ref_stop_ms"`
	SimZombieAccum bool   `json:"sim_zombie_accum"`
	RefZombieAccum bool   `json:"ref_zombie_accum"`
	MaxZombies     int    `json:"max_zombies"`
	Match          bool   `json:"match"`
}

type FixRow struct {
	Scenario      string `json:"scenario"`
	Fix           string `json:"fix"`
	SolvesStop    bool   `json:"solves_stop"`    // 解决被强杀
	SolvesZombies bool   `json:"solves_zombies"` // 解决僵尸积累
	NewProblem    string `json:"new_problem"`    // 引入的新问题（没有则为空）
}

type EvalReport struct {
	Cases           []CaseReport `json:"cases"`
	Total           int          `json:"total"`
	MatchCount      int          `json:"match_count"`
	Accuracy        float64      `json:"accuracy"`          // 判断和真实结果对上的比例
	AvgStopMs       float64      `json:"avg_stop_ms"`       // 平均退出时间
	ForcedRatio     float64      `json:"forced_ratio"`      // 被强杀的比例
	AvgMaxZombies   float64      `json:"avg_max_zombies"`   // 平均积累孤儿/僵尸数
	BaselineWaitMs  int64        `json:"baseline_wait_ms"`  // 基线：统一调长的等待时间
	BaselineForced  float64      `json:"baseline_forced"`   // 基线被强杀比例
	BaselineAvgStop float64      `json:"baseline_avg_stop"` // 基线平均退出时间
	BestFixForced   float64      `json:"best_fix_forced"`   // 对症修复后被强杀比例
	BestFixAvgStop  float64      `json:"best_fix_avg_stop"`
	FixRows         []FixRow     `json:"fix_rows"`
}

func forcedOf(r *RunResult) bool {
	return r.SigKilled || len(r.SurvivorsAtKill) > 0
}

func zombieAccumOf(r *RunResult) bool {
	return r.ProjectedFillSec > 0
}

func matchCase(sim *RunResult, exp Expected) bool {
	if forcedOf(sim) != exp.SigKilled {
		return false
	}
	if zombieAccumOf(sim) != exp.ZombieAccum {
		return false
	}
	diff := sim.StopDurationMs - exp.StopMs
	if diff < 0 {
		diff = -diff
	}
	return diff <= 100
}

func EvalCorpus() *EvalReport {
	rep := &EvalReport{BaselineWaitMs: 120000}
	corpus := Corpus()
	rep.Total = len(corpus)

	var stopSum, zombieSum float64
	var forcedCount int

	for _, s := range corpus {
		sim := RunScenario(s)
		exp := ReferenceOutcome(s)
		cr := CaseReport{
			Name:           s.Name,
			SimForced:      forcedOf(sim),
			RefForced:      exp.SigKilled,
			SimStopMs:      sim.StopDurationMs,
			RefStopMs:      exp.StopMs,
			SimZombieAccum: zombieAccumOf(sim),
			RefZombieAccum: exp.ZombieAccum,
			MaxZombies:     sim.MaxZombies,
			Match:          matchCase(sim, exp),
		}
		if cr.Match {
			rep.MatchCount++
		}
		rep.Cases = append(rep.Cases, cr)
		stopSum += float64(sim.StopDurationMs)
		zombieSum += float64(sim.MaxZombies)
		if cr.SimForced {
			forcedCount++
		}
	}

	n := float64(rep.Total)
	rep.Accuracy = float64(rep.MatchCount) / n
	rep.AvgStopMs = stopSum / n
	rep.ForcedRatio = float64(forcedCount) / n
	rep.AvgMaxZombies = zombieSum / n

	// ---- 基线：什么都不改，统一把等待时间调到 120s ----
	var bForced int
	var bStop float64
	for _, s := range corpus {
		cp := *s
		cp.StopTimeoutMs = rep.BaselineWaitMs
		r := RunScenario(&cp)
		if forcedOf(r) {
			bForced++
		}
		bStop += float64(r.StopDurationMs)
	}
	rep.BaselineForced = float64(bForced) / n
	rep.BaselineAvgStop = bStop / n

	// ---- 对症修复：每个场景取能让它干净退出的修复 ----
	var fForced int
	var fStop float64
	for _, s := range corpus {
		exp := ReferenceOutcome(s)
		best := RunScenario(s) // 不修
		bestScore := scoreRun(best)
		for fixName, fixed := range fixVariants(s) {
			fr := RunScenario(fixed)
			row := FixRow{
				Scenario:      s.Name,
				Fix:           fixName,
				SolvesStop:    !forcedOf(fr),
				SolvesZombies: !zombieAccumOf(fr),
				NewProblem:    detectNewProblem(s, fixed, fr),
			}
			rep.FixRows = append(rep.FixRows, row)
			if sc := scoreRun(fr); sc > bestScore {
				bestScore = sc
				best = fr
			}
		}
		_ = exp
		if forcedOf(best) {
			fForced++
		}
		fStop += float64(best.StopDurationMs)
	}
	rep.BestFixForced = float64(fForced) / n
	rep.BestFixAvgStop = fStop / n
	return rep
}

// 打分：干净退出 > 僵尸不积累 > 退出快
func scoreRun(r *RunResult) float64 {
	sc := 0.0
	if !forcedOf(r) {
		sc += 1000
	}
	if !zombieAccumOf(r) {
		sc += 100
	}
	sc -= float64(r.StopDurationMs) / 1000.0
	return sc
}

// 修复后仍然存在的问题 / 新引入的问题
func detectNewProblem(orig, fixed *Scenario, r *RunResult) string {
	var probs []string
	if forcedOf(r) {
		switch {
		case fixed.Program.Beh.OnTerm == TAIgnore || fixed.Program.Beh.OnTerm == TAHandlerStay:
			probs = append(probs, "应用自己忽略信号，什么入口都救不了")
		case fixed.Program.Beh.OnTerm == TANone && fixed.Entry.Mode == "exec_form":
			probs = append(probs, "应用成了头号进程却没注册处理器，内核照样丢弃信号")
		case fixed.Program.Beh.GraceMs > fixed.StopTimeoutMs:
			probs = append(probs, "清理时间超过平台等待，照样被强杀")
		default:
			probs = append(probs, "仍会被强杀")
		}
	}
	if zombieAccumOf(r) {
		if fixed.Entry.Mode == "init" {
			probs = append(probs, "tini 只回收过继来的孤儿，管不了应用自己 fork 又不 wait 的僵尸")
		} else {
			probs = append(probs, "僵尸仍在积累")
		}
	}
	if fixed.SignalToGroup && fixed.Program.DoubleFork {
		probs = append(probs, "守护进程 setsid 后在新会话，进程组信号够不着")
	}
	if fixed.Entry.Mode == "exec_form" && fixed.Program.DoubleFork && !fixed.Program.Beh.ReapsDirect {
		probs = append(probs, "应用当上头号进程就得承担回收责任，它不 wait 孤儿就变僵尸")
	}
	if len(probs) == 0 {
		return ""
	}
	return joinSemicolon(probs)
}

func joinSemicolon(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += "；"
		}
		out += s
	}
	return out
}

// ---------- 文本报告 ----------

func PrintEvalReport(rep *EvalReport) {
	fmt.Println("================ 语料评估 ================")
	fmt.Printf("场景总数: %d\n", rep.Total)
	fmt.Printf("判断和真实结果对上的比例: %d/%d = %.0f%%\n", rep.MatchCount, rep.Total, rep.Accuracy*100)
	fmt.Printf("平均退出时间: %.1fs\n", rep.AvgStopMs/1000)
	fmt.Printf("被强杀的比例: %.0f%%\n", rep.ForcedRatio*100)
	fmt.Printf("平均积累僵尸进程数: %.1f\n", rep.AvgMaxZombies)
	fmt.Println()
	fmt.Println("---------------- 逐场景对照 ----------------")
	for _, c := range rep.Cases {
		mark := "✓"
		if !c.Match {
			mark = "✗"
		}
		fmt.Printf("%s %-26s 强杀[仿真:%v 真实:%v] 退出[仿真:%s 真实:%s] 僵尸积累[仿真:%v 真实:%v] 峰值僵尸:%d\n",
			mark, c.Name, c.SimForced, c.RefForced, fmtMs(c.SimStopMs), fmtMs(c.RefStopMs),
			c.SimZombieAccum, c.RefZombieAccum, c.MaxZombies)
	}
	fmt.Println()
	fmt.Println("---------------- 和统一调长等待时间对比 ----------------")
	fmt.Printf("现状（等 30s）:           被强杀 %.0f%%，平均退出 %.1fs\n", rep.ForcedRatio*100, rep.AvgStopMs/1000)
	fmt.Printf("统一调长（等 120s）:      被强杀 %.0f%%，平均退出 %.1fs\n", rep.BaselineForced*100, rep.BaselineAvgStop/1000)
	fmt.Printf("对症修复（仍等 30s）:     被强杀 %.0f%%，平均退出 %.1fs\n", rep.BestFixForced*100, rep.BestFixAvgStop/1000)
	fmt.Println("说明：调长等待只能救“清理慢”的服务；收不到信号、忽略信号、")
	fmt.Println("      处理了不退出的服务等多久都没用，还白白拖慢每次发版。")
}
