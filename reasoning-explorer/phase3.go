package main

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// phase3 runs a matrix over the reasoning config: same model, same prompt,
// only the "reasoning" object changes.

func phase3() error {
	n := envInt("PHASE3_N", 10)
	maxTok := envInt("PHASE3_MAX_TOKENS", 4096)
	provider := os.Getenv("PHASE3_PROVIDER")
	if provider == "" {
		provider = "StreamLake"
	}
	const concurrency = 4

	truev, falsev := true, false
	matrix := []struct {
		label  string
		config *ReasoningConfig
	}{
		{"effort-low", &ReasoningConfig{Effort: "low"}},
		{"effort-medium", &ReasoningConfig{Effort: "medium"}},
		{"effort-high", &ReasoningConfig{Effort: "high"}},
		{"budget-512", &ReasoningConfig{MaxTokens: 512}},
		{"exclude", &ReasoningConfig{Exclude: &truev}},
		{"default", nil}, // no reasoning param at all
	}

	type sample struct {
		reasonTok, complTok int
		returned            bool
		latency             time.Duration
		cost                float64
		finish, provider    string
		err                 error
	}
	results := make([][]sample, len(matrix))
	for i := range results {
		results[i] = make([]sample, n)
	}

	fmt.Printf("phase3: %d configs x %d samples, provider=%s, max_tokens=%d (logs in ./logs)\n",
		len(matrix), n, provider, maxTok)

	verbose = false // 60 full JSON dumps would bury the table; logs still written
	defer func() { verbose = true }()

	var wg sync.WaitGroup
	sem := make(chan struct{}, concurrency)
	var mu sync.Mutex
	done := 0
	for ci, m := range matrix {
		for si := 0; si < n; si++ {
			wg.Add(1)
			go func(ci, si int, label string, cfg *ReasoningConfig) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				req := ChatRequest{
					Model:     phase2Model,
					Messages:  []Message{{Role: "user", Content: puzzlePrompt}},
					Reasoning: cfg,
					MaxTokens: maxTok,
					Provider:  &ProviderPrefs{Order: []string{provider}, AllowFallbacks: &falsev},
					Usage:     &UsageRequest{Include: true},
				}
				// Sample index in the label keeps concurrent log filenames unique.
				res, err := sendChat(fmt.Sprintf("phase3-%s-%02d", label, si+1), req)
				s := sample{err: err}
				if err == nil {
					p := res.Parsed
					c := p.Choices[0]
					s.complTok = p.Usage.CompletionTokens
					s.latency = res.Latency
					s.cost = p.Usage.Cost
					s.finish = c.FinishReason
					s.provider = p.Provider
					s.returned = c.Message.Reasoning != "" || len(c.Message.ReasoningDetails) > 0
					if p.Usage.CompletionTokensDetails != nil {
						s.reasonTok = p.Usage.CompletionTokensDetails.ReasoningTokens
					}
				}
				results[ci][si] = s
				mu.Lock()
				done++
				fmt.Printf("\r  %d/%d done", done, len(matrix)*n)
				mu.Unlock()
			}(ci, si, m.label, m.config)
		}
	}
	wg.Wait()
	fmt.Println()

	fmt.Println("\n=== PHASE 3 COMPARISON (model:", phase2Model, ") ===")
	fmt.Printf("%-13s | %3s | %-21s | %-9s | %-8s | %-8s | %-7s | %-10s | %s\n",
		"config", "ok", "reasoning mean±sd", "min-max", "visible", "text", "latency", "cost/call", "finish / provider")
	fmt.Println(strings.Repeat("-", 120))
	reasonByLabel := map[string][]int{}
	var total float64
	for ci, m := range matrix {
		var reason, visible []int
		var lat time.Duration
		var cost float64
		returned := 0
		finishes, provs := map[string]int{}, map[string]int{}
		for _, s := range results[ci] {
			if s.err != nil {
				fmt.Printf("  !! %s: %v\n", m.label, s.err)
				continue
			}
			reason = append(reason, s.reasonTok)
			visible = append(visible, s.complTok-s.reasonTok)
			lat += s.latency
			cost += s.cost
			if s.returned {
				returned++
			}
			finishes[s.finish]++
			provs[s.provider]++
		}
		ok := len(reason)
		total += cost
		if ok == 0 {
			fmt.Printf("%-13s | %3d | all requests failed\n", m.label, ok)
			continue
		}
		reasonByLabel[m.label] = reason
		mean, sd := meanSD(reason)
		vmean, _ := meanSD(visible)
		lo, hi := minMax(reason)
		fmt.Printf("%-13s | %3d | %8.0f ± %-10.0f | %4d-%-4d | %8.0f | %3d/%-4d | %6.1fs | $%.6f | %s / %s\n",
			m.label, ok, mean, sd, lo, hi, vmean, returned, ok,
			lat.Seconds()/float64(ok), cost/float64(ok), countStr(finishes), countStr(provs))
	}
	fmt.Printf("total cost: $%.4f\n", total)

	// How often does a random low sample out-reason a random high one?
	// ~50% means effort has no effect; ~0% means high reliably reasons more.
	if lo, hi := reasonByLabel["effort-low"], reasonByLabel["effort-high"]; len(lo) > 0 && len(hi) > 0 {
		inv := 0
		for _, a := range lo {
			for _, b := range hi {
				if a > b {
					inv++
				}
			}
		}
		pairs := len(lo) * len(hi)
		fmt.Printf("\ninversion rate: low > high in %d/%d pairs (%.0f%%)  [50%% = effort ignored, 0%% = high always reasons more]\n",
			inv, pairs, 100*float64(inv)/float64(pairs))
	}
	return nil
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

func meanSD(xs []int) (float64, float64) {
	var sum float64
	for _, x := range xs {
		sum += float64(x)
	}
	mean := sum / float64(len(xs))
	if len(xs) < 2 {
		return mean, 0
	}
	var ss float64
	for _, x := range xs {
		d := float64(x) - mean
		ss += d * d
	}
	return mean, math.Sqrt(ss / float64(len(xs)-1))
}

func minMax(xs []int) (int, int) {
	lo, hi := xs[0], xs[0]
	for _, x := range xs[1:] {
		lo, hi = min(lo, x), max(hi, x)
	}
	return lo, hi
}

// countStr renders {"stop":9,"length":1} as "stop×9 length×1", sorted for stable output.
func countStr(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s×%d", k, m[k])
	}
	return strings.Join(parts, " ")
}
