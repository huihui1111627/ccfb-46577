package main

import (
	"fmt"
	"os"
)

// 容器进程树与信号仿真诊断工具
//
// 用法：
//   procsim list            列出全部测试场景
//   procsim run <场景名>     推演单个场景的停止过程
//   procsim eval            跑整个语料，对照真实结果，输出指标
//   procsim fixes           对比四种修复方案
//   procsim batch [目录]     批量诊断服务入口配置（默认 testdata/services）
//   procsim serve [端口]     启动可视化页面（默认 :8080）

func main() {
	cmd := "eval"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "list":
		for _, s := range Corpus() {
			fmt.Printf("%-28s %s\n", s.Name, s.Desc)
		}
	case "run":
		if len(os.Args) < 3 {
			fmt.Println("用法: procsim run <场景名>")
			os.Exit(1)
		}
		s := FindScenario(os.Args[2])
		if s == nil {
			fmt.Println("场景不存在，用 procsim list 查看")
			os.Exit(1)
		}
		PrintRun(RunScenario(s))
	case "eval":
		PrintEvalReport(EvalCorpus())
	case "fixes":
		PrintFixes()
	case "batch":
		dir := "testdata/services"
		if len(os.Args) > 2 {
			dir = os.Args[2]
		}
		ds, err := DiagnoseDir(dir)
		if err != nil {
			fmt.Println("诊断失败:", err)
			os.Exit(1)
		}
		PrintDiagnosis(ds)
	case "serve":
		addr := ":8080"
		if len(os.Args) > 2 {
			addr = ":" + os.Args[2]
		}
		Serve(addr)
	default:
		fmt.Println("未知命令:", cmd)
		os.Exit(1)
	}
}

func PrintRun(r *RunResult) {
	fmt.Printf("================ 场景: %s ================\n", r.Scenario)
	fmt.Println(r.Desc)
	fmt.Println("---------------- 推演过程 ----------------")
	for _, e := range r.Log {
		fmt.Printf("[%8dms] %s\n", e.T, e.Msg)
	}
	fmt.Println("---------------- 结论 ----------------")
	fmt.Printf("停止耗时: %s\n", fmtMs(r.StopDurationMs))
	if r.CleanStop {
		fmt.Println("结果: 干净退出，没有被强杀")
	} else {
		fmt.Println("结果: 被强杀 / 有进程没退干净")
	}
	if len(r.ReachedByTerm) > 0 {
		fmt.Printf("收到 SIGTERM 的进程: %v\n", r.ReachedByTerm)
	}
	if len(r.IgnoredTerm) > 0 {
		fmt.Printf("信号被丢弃/忽略: %v\n", r.IgnoredTerm)
	}
	if len(r.SurvivorsAtKill) > 0 {
		fmt.Printf("强杀时还没退的进程: %v\n", r.SurvivorsAtKill)
	}
	fmt.Printf("峰值僵尸进程数: %d，结束时剩余: %d\n", r.MaxZombies, r.ZombiesAtEnd)
	if r.ProjectedFillSec > 0 {
		fmt.Printf("僵尸持续积累，预计 %.1f 小时后撑满进程表\n", r.ProjectedFillSec/3600)
	}
	if r.PidsExhaustedAt >= 0 {
		fmt.Printf("进程表在 %dms 被撑满，fork 失败 %d 次\n", r.PidsExhaustedAt, r.ForkFailures)
	}
}

func PrintFixes() {
	fmt.Println("================ 四种修复方案对比 ================")
	for _, s := range Corpus() {
		orig := RunScenario(s)
		if !forcedOf(orig) && !zombieAccumOf(orig) {
			continue // 本来就没问题的不需要修
		}
		fmt.Printf("\n■ %s（现状：%s）\n", s.Name, statusLine(orig))
		for fixName, fixed := range fixVariants(s) {
			fr := RunScenario(fixed)
			line := fmt.Sprintf("    %-10s → %s", fixName, statusLine(fr))
			if np := detectNewProblem(s, fixed, fr); np != "" {
				line += "（注意：" + np + "）"
			}
			fmt.Println(line)
		}
	}
	fmt.Println()
}

func statusLine(r *RunResult) string {
	s := ""
	if forcedOf(r) {
		s += "被强杀"
	} else {
		s += "干净退出(" + fmtMs(r.StopDurationMs) + ")"
	}
	if zombieAccumOf(r) {
		s += "，僵尸持续积累"
	} else if r.MaxZombies > 0 {
		s += fmt.Sprintf("，残留僵尸%d个", r.MaxZombies)
	}
	return s
}
