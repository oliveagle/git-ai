package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/feder-cr/git-ai/sdk"
)

// readsPass is one timed pass of the read workload.
type readsPass struct {
	Duration time.Duration
	Objects  int
	Bytes    int64
}

// ReadsResult is the result of "graft-bench reads".
type ReadsResult struct {
	// Branch is the branch the workload read.
	Branch string `json:"branch"`
	// Tip is the object ID of the branch at the start of the run.
	Tip           string `json:"tip"`
	// TreeOID is the object ID of the tree of tip, the listing the tier
	// serves from memory.
	TreeOID       string `json:"tree_oid"`
	Iterations    int    `json:"iterations"`
	Passes        []readsPass
	MinDuration   time.Duration `json:"min_duration"`
	MaxDuration   time.Duration `json:"max_duration"`
	MedianDuration time.Duration `json:"median_duration"`
	// Objects and Bytes are the counts of one pass.
	Objects int   `json:"objects"`
	Bytes   int64 `json:"bytes"`
}

// runReads implements "graft-bench reads --address ADDR --repo REPO --branch B".
// It measures one development read: resolve the branch, list its tree
// recursively and fetch every blob. Nothing is written or cloned, so the same
// workload can be pointed at a Gitaly directly or at a graft-cache tier that
// fronts it — the difference is what a remote development workflow pays in
// either case.
func runReads(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("graft-bench reads", flag.ContinueOnError)
	fs.SetOutput(stderr)
	address := fs.String("address", "", "server address, e.g. unix:/run/gitaly.sock (a graft-cache tier works too)")
	storage := fs.String("storage", sdk.DefaultStorage, "storage name")
	token := fs.String("token", "", "server shared token (default $GRAFT_TOKEN)")
	agentKey := fs.String("agent-key", "", "private key of the agent (default $GRAFT_AGENT_KEY)")
	repo := fs.String("repo", "", "relative path of the repository (required)")
	branch := fs.String("branch", "", "branch to read (required)")
	iterations := fs.Int("iterations", 5, "number of timed passes")
	format := fs.String("format", "table", "output format: table or json")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *address == "" || *repo == "" || *branch == "" {
		fmt.Fprintln(stderr, "graft-bench: reads needs --address, --repo and --branch")
		return 2
	}
	if *iterations < 1 {
		fmt.Fprintln(stderr, "graft-bench: --iterations must be at least 1")
		return 2
	}

	if *token == "" {
		*token = os.Getenv("GRAFT_TOKEN")
	}
	if *agentKey == "" {
		*agentKey = os.Getenv("GRAFT_AGENT_KEY")
	}

	dialOpts := []sdk.DialOption{sdk.WithStorage(*storage)}
	switch {
	case *token != "":
		dialOpts = append(dialOpts, sdk.WithToken(*token))
	case *agentKey != "":
		dialOpts = append(dialOpts, sdk.WithAgentKey(*agentKey))
	}
	client, err := sdk.Dial(ctx, *address, dialOpts...)
	if err != nil {
		fmt.Fprintf(stderr, "graft-bench: dial %s: %v\n", *address, err)
		return 1
	}
	defer func() { _ = client.Close() }()

	res, err := runReadsWorkload(ctx, client.Repo(*repo), *branch, *iterations)
	if err != nil {
		fmt.Fprintf(stderr, "graft-bench: %v\n", err)
		return 1
	}
	res.Branch = *branch

	if *format == "json" {
		if err := writeReadsJSON(stdout, res); err != nil {
			fmt.Fprintf(stderr, "graft-bench: write output: %v\n", err)
			return 1
		}
		return 0
	}
	if err := writeReadsTable(stdout, res); err != nil {
		fmt.Fprintf(stderr, "graft-bench: write output: %v\n", err)
		return 1
	}
	return 0
}

// runReadsWorkload measures iterations full passes of the read workload.
func runReadsWorkload(ctx context.Context, repo *sdk.Repo, branch string, iterations int) (*ReadsResult, error) {
	tip, err := repo.ResolveRevision(ctx, branch)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", branch, err)
	}
	// The listing is selected by tree ID, so that a cache tier serves it
	// from memory: tree-ID listings are immutable and the tier caches those
	// and nothing else. The commit OID of a branch is immutable within the
	// run, so the tree is stable for every pass.
	treeOID, err := repo.TreeID(ctx, tip)
	if err != nil {
		return nil, fmt.Errorf("resolve the tree of %s: %w", tip, err)
	}

	passes := make([]readsPass, 0, iterations)
	var objects int
	var bytes int64
	for i := 0; i < iterations; i++ {
		pass, err := readOnce(ctx, repo, treeOID)
		if err != nil {
			return nil, fmt.Errorf("pass %d: %w", i+1, err)
		}
		passes = append(passes, pass)
		// The passes are identical; keep the last one's counts.
		objects, bytes = pass.Objects, pass.Bytes
	}

	durations := make([]time.Duration, 0, len(passes))
	for _, p := range passes {
		durations = append(durations, p.Duration)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })

	return &ReadsResult{
		Tip:            tip,
		TreeOID:       treeOID,
		Iterations:     iterations,
		Passes:         passes,
		MinDuration:    durations[0],
		MaxDuration:    durations[len(durations)-1],
		MedianDuration: durations[len(durations)/2],
		Objects:        objects,
		Bytes:          bytes,
	}, nil
}

// readOnce reads the tree of treeOID once: one recursive listing and one
// batched fetch of every blob of it.
func readOnce(ctx context.Context, repo *sdk.Repo, treeOID string) (readsPass, error) {
	start := time.Now()

	entries, err := repo.ListTreeAt(ctx, treeOID, true)
	if err != nil {
		return readsPass{}, err
	}

	var bytes int64
	blobs := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		blobs = append(blobs, e.OID)
		bytes += e.Size
	}
	if len(blobs) == 0 {
		return readsPass{Duration: time.Since(start)}, nil
	}

	got, err := repo.GetObjects(ctx, blobs)
	if err != nil {
		return readsPass{}, err
	}

	return readsPass{
		Duration: time.Since(start),
		Objects:  len(got),
		Bytes:    bytes,
	}, nil
}

func writeReadsJSON(w io.Writer, res *ReadsResult) error {
	type passJSON struct {
		Duration time.Duration `json:"duration"`
		Objects  int           `json:"objects"`
		Bytes    int64         `json:"bytes"`
	}
	type output struct {
		Branch       string        `json:"branch"`
		Tip          string        `json:"tip"`
		TreeOID      string        `json:"tree_oid"`
		Iterations   int           `json:"iterations"`
		Passes       []passJSON    `json:"passes"`
		MinDuration  time.Duration `json:"min_duration"`
		MaxDuration  time.Duration `json:"max_duration"`
		Median       time.Duration `json:"median_duration"`
		Objects      int           `json:"objects"`
		Bytes        int64         `json:"bytes"`
	}
	out := output{
		Branch:      res.Branch,
		Tip:         res.Tip,
		TreeOID:     res.TreeOID,
		Iterations:  res.Iterations,
		MinDuration: res.MinDuration,
		MaxDuration: res.MaxDuration,
		Median:      res.MedianDuration,
		Objects:     res.Objects,
		Bytes:       res.Bytes,
	}
	for _, p := range res.Passes {
		out.Passes = append(out.Passes, passJSON{Duration: p.Duration, Objects: p.Objects, Bytes: p.Bytes})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

func writeReadsTable(w io.Writer, res *ReadsResult) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "label\treads\n")
	fmt.Fprintf(tw, "mode\tread workload\n")
	fmt.Fprintf(tw, "branch\t%s\n", res.Branch)
	fmt.Fprintf(tw, "tip\t%s\n", res.Tip)
	fmt.Fprintf(tw, "tree\t%s\n", res.TreeOID)
	fmt.Fprintf(tw, "iterations\t%d\n", res.Iterations)
	fmt.Fprintf(tw, "objects\t%d\n", res.Objects)
	fmt.Fprintf(tw, "bytes\t%d\n", res.Bytes)
	fmt.Fprintf(tw, "min\t%s\n", res.MinDuration.Round(time.Millisecond))
	fmt.Fprintf(tw, "median\t%s\n", res.MedianDuration.Round(time.Millisecond))
	fmt.Fprintf(tw, "max\t%s\n", res.MaxDuration.Round(time.Millisecond))
	if res.MedianDuration > 0 && res.Bytes > 0 {
		fmt.Fprintf(tw, "throughput\t%.1f bytes/s (median pass)\n", float64(res.Bytes)/res.MedianDuration.Seconds())
	}
	return tw.Flush()
}
