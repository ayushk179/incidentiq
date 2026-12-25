// Command eval runs the evaluation cases against a provider and writes the
// results to eval/results/. A real provider costs quota, so it only runs
// with -yes after printing how many requests it plans to make.
//
//	go run ./cmd/eval -provider mock
//	go run ./cmd/eval -provider gemini -model gemini-3.6-flash -yes
//	go run ./cmd/eval -provider gemini -cases A,H -yes
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ayushk179/incidentiq/internal/config"
	"github.com/ayushk179/incidentiq/internal/eval"
	"github.com/ayushk179/incidentiq/internal/investigation"
	"github.com/ayushk179/incidentiq/internal/llm/gemini"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "eval:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		provider = flag.String("provider", "mock", "mock or gemini")
		modelArg = flag.String("model", gemini.DefaultModel, "model name (gemini)")
		only     = flag.String("cases", "", "comma-separated case IDs (default: all)")
		outDir   = flag.String("out", "eval/results", "directory for result files")
		deps     = flag.String("deps", "order-service:payment-service|inventory-service", "service dependencies")
		rpm      = flag.Int("rpm", 5, "requests per minute (gemini)")
		yes      = flag.Bool("yes", false, "confirm spending quota on a real provider")
		verbose  = flag.Bool("v", false, "log pipeline steps")
	)
	flag.Parse()

	cases, err := eval.LoadCases()
	if err != nil {
		return err
	}
	if *only != "" {
		ids := strings.Split(strings.ToUpper(*only), ",")
		cases = slices.DeleteFunc(cases, func(c eval.Case) bool { return !slices.Contains(ids, c.ID) })
		if len(cases) == 0 {
			return fmt.Errorf("no cases match %q", *only)
		}
	}

	allServices := []string{"order-service", "payment-service", "inventory-service"}
	graph, err := config.ParseDependencies(*deps, allServices)
	if err != nil {
		return err
	}

	var (
		p     investigation.Provider
		label string
	)
	switch *provider {
	case "mock":
		p, label = investigation.NewMockProvider(graph), "mock"
	case "gemini":
		key := os.Getenv("GEMINI_API_KEY")
		if key == "" {
			return fmt.Errorf("GEMINI_API_KEY is not set (try: set -a; . ./.env; set +a)")
		}
		g, err := gemini.New(gemini.Config{APIKey: key, Model: *modelArg, RPM: *rpm, MaxRetries: 2}, nil)
		if err != nil {
			return err
		}
		p, label = g, strings.TrimPrefix(*modelArg, "models/")
		fmt.Printf("%d cases on %s: at least %d requests (up to %d with repairs), about %s at %d/min.\n",
			len(cases), *modelArg, len(cases), 2*len(cases),
			(time.Duration(len(cases)) * time.Minute / time.Duration(max(*rpm, 1))).Round(time.Second), *rpm)
		if !*yes {
			fmt.Println("Nothing sent. Re-run with -yes to spend the quota.")
			return nil
		}
	default:
		return fmt.Errorf("unknown provider %q", *provider)
	}

	level := slog.LevelWarn
	if *verbose {
		level = slog.LevelInfo
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	results := eval.Run(ctx, p, cases, eval.Options{Graph: graph, Logger: logger})

	date := time.Now().UTC().Format("2006-01-02")
	title := fmt.Sprintf("%s, %s (%s)", label, date, p.Model())
	md := eval.Markdown(title, results)
	fmt.Println(md)

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	base := filepath.Join(*outDir, date+"-"+label)
	path := base
	for i := 2; fileExists(path + ".json"); i++ { // never overwrite an earlier run
		path = fmt.Sprintf("%s-%d", base, i)
	}
	out, err := json.MarshalIndent(map[string]any{
		"date": time.Now().UTC().Format(time.RFC3339), "provider": p.Name(), "model": p.Model(),
		"summary": eval.Summarize(results), "results": results,
	}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".json", append(out, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(path+".md", []byte(md), 0o644); err != nil {
		return err
	}
	if err := writeTranscripts(path+"-prompts", results); err != nil {
		return err
	}
	fmt.Println("saved", path+".json, .md and -prompts/")
	return nil
}

// writeTranscripts saves what the model was sent and answered, per case,
// so prompts can be reviewed by a human. The inputs are already redacted
// by the context builder: these files contain what left the process.
func writeTranscripts(dir string, results []eval.Result) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	sys := "# System prompt\n\n~~~text\n" + eval.SystemPrompt(results) + "\n~~~\n"
	if err := os.WriteFile(filepath.Join(dir, "system-prompt.md"), []byte(sys), 0o644); err != nil {
		return err
	}
	for _, r := range results {
		name := filepath.Join(dir, "case-"+r.CaseID+".md")
		if err := os.WriteFile(name, []byte(eval.Transcript(r)), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
