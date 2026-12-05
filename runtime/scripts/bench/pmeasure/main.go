// Command pmeasure runs a command N times and prints one JSON object per run: wall time, CPU time
// and peak memory. It is the measuring half of scripts/bench/bench.mjs; see runtime/AGENTS.md.
//
// stdin is empty and stderr is discarded; stdout goes to -stdout (default: discarded).
// On Windows the child runs in a job object, so CPU and committed memory cover the whole process
// tree (e.g. a PowerShell the child spawns). Elsewhere the numbers come from wait4's rusage.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
)

type result struct {
	Run      int     `json:"run"`
	Exit     int     `json:"exit"`
	WallMs   float64 `json:"wallMs"`
	UserMs   float64 `json:"userMs"`
	KernelMs float64 `json:"kernelMs"`
	// Processes in the tree, counting the child itself; 0 where the platform cannot tell.
	Processes int `json:"processes"`
	// Peak resident set (working set on Windows) of the child process.
	PeakRSSMB float64 `json:"peakRssMB"`
	// Peak committed memory of the whole process tree; 0 where the platform cannot tell.
	PeakCommitMB float64 `json:"peakCommitMB"`
}

func main() {
	n := flag.Int("n", 10, "measured runs")
	warmup := flag.Int("warmup", 2, "unreported runs before the measured ones")
	stdout := flag.String("stdout", "", "file that receives the child's stdout (default: discarded)")
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: pmeasure [-n N] [-warmup W] [-stdout file] -- command [args...]")
		os.Exit(2)
	}
	enc := json.NewEncoder(os.Stdout)
	for i := -*warmup; i < *n; i++ {
		r, err := measure(args, *stdout)
		if err != nil {
			fmt.Fprintln(os.Stderr, "pmeasure:", err)
			os.Exit(1)
		}
		if i < 0 {
			continue
		}
		r.Run = i
		if err := enc.Encode(r); err != nil {
			fmt.Fprintln(os.Stderr, "pmeasure:", err)
			os.Exit(1)
		}
	}
}

func mb(bytes uint64) float64 { return float64(bytes) / (1 << 20) }
