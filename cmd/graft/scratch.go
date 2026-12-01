package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/feder-cr/git-ai/internal/graft/scratchsweep"
	"github.com/feder-cr/git-ai/sdk"
)

// scratchSynopsis is the command line of graft scratch.
const scratchSynopsis = `usage: graft scratch create [--ttl DURATION] [--default-branch NAME] [--json]
       graft scratch list [--json]
       graft scratch export SCRATCH [--rev REV] -o FILE
       graft scratch publish SCRATCH [--rev REV] [--json]
       graft scratch promote SCRATCH [--json]
       graft scratch sweep [--json]`

// scratchUsage lists the subcommands of graft scratch.
const scratchUsage = "scratch requires a subcommand: create, list, export, publish, promote, sweep (" + scratchSynopsis + ")"

// scratchHelp explains graft scratch below its synopsis.
const scratchHelp = `Scratches are temporary: their name is a bare UUID — never a .git name, never mistaken for a repository — they expire after a short
life, and they are swept away (doc/graft/PLAN17.md). A scratch is not a
repository: it is a temporary workspace with no mirror requirement and no
formal repository attributes. An agent works in one like a temporary library;
an operator exports it, publishes it to the artifact store, or promotes it
to a formal repository.

- create makes a scratch (a bare UUID name, the default branch set) and its initial
  commit (README.md), like the initial commit of graft repo create
  --initial-commit. It needs the server address; with an agent key an agent
  may create one too.
- list shows the scratches, their owner, and when they expire.
- export SCRATCH streams the tar archive of a revision (default: the default
  branch) to -o FILE, or to stdout without -o.
- publish SCRATCH uploads that archive to the object store of the storage core
  and prints the key: the artifact step. It is an operator action.
- promote SCRATCH takes a scratch out of the scratch lifecycle: its kind
  becomes formal, its expiry clears, and the mirror policy applies to it from
  then on. It also lands a pipeline file (.woodpecker.yaml) on the branch HEAD
  points to, so that the promoted repository carries its own CI wiring (repo-
  carried config: the pipeline file is checked in, edited and owned by the
  repository). The landed file is a placeholder: its build step fails on
  purpose until the operator inserts the real build steps, so no checkpoint
  is published for an untested tree. It is an operator action.
- sweep archives the expired scratches through the archive lifecycle: a swept
  scratch is purged by the archive, never deleted directly. It is the job the
  worker runs on a schedule, callable by hand. It is an operator action.`

// scratchFlags holds the flags of graft scratch.
type scratchFlags struct {
	ttl           time.Duration
	defaultBranch string
	rev           string
	output        string
}

// scratchCommand returns the scratch command.
func scratchCommand() command {
	f := &scratchFlags{}
	return command{
		bind: func(fs *flag.FlagSet, o *options) {
			fs.Usage = func() {
				fmt.Fprintf(fs.Output(), "%s\n\n%s\n\nflags:\n", scratchSynopsis, scratchHelp)
				fs.PrintDefaults()
			}
			fs.DurationVar(&f.ttl, "ttl", 0, "how long the scratch lives (default: the server's, 24h; at most 7 days)")
			fs.StringVar(&f.defaultBranch, "default-branch", "main", "the branch HEAD of a new scratch points to")
			fs.StringVar(&f.rev, "rev", "", "the revision to export or publish (default: the default branch)")
			fs.StringVar(&f.output, "o", "", "the file the export is written to (default: stdout)")
			fs.BoolVar(&o.jsonOut, "json", false, "print the result as one JSON object")
		},
		run: func(ctx context.Context, out io.Writer, o *options, args []string) error {
			return cmdScratch(ctx, out, o, f, args)
		},
	}
}

// cmdScratch dispatches a scratch subcommand. Arguments are checked before
// the server is contacted.
func cmdScratch(ctx context.Context, out io.Writer, o *options, f *scratchFlags, args []string) error {
	if len(args) == 0 {
		return usagef("%s", scratchUsage)
	}
	switch args[0] {
	case "create":
		return scratchCreate(ctx, out, o, f, args[1:])
	case "list":
		return scratchList(ctx, out, o, args[1:])
	case "export":
		return scratchExport(ctx, out, o, f, args[1:])
	case "publish":
		return scratchPublish(ctx, out, o, f, args[1:])
	case "promote":
		return scratchPromote(ctx, out, o, args[1:])
	case "sweep":
		return scratchSweep(ctx, out, o, args[1:])
	default:
		return usagef("unknown scratch subcommand %q: %s", args[0], scratchUsage)
	}
}

// scratchCreateResult is the JSON output of graft scratch create.
type scratchCreateResult struct {
	Scratch          string `json:"scratch"`
	Storage          string `json:"storage"`
	DefaultBranch    string `json:"default_branch"`
	Owner            string `json:"owner"`
	ExpiresAt        string `json:"expires_at"`
	InitialCommit    string `json:"initial_commit,omitempty"`
	InitialCommitNew bool   `json:"initial_commit_created,omitempty"`
}

func scratchCreate(ctx context.Context, out io.Writer, o *options, f *scratchFlags, args []string) error {
	if len(args) != 0 {
		return usagef("scratch create takes no arguments: %s", scratchSynopsis)
	}
	if o.address == "" {
		return usagef("scratch create needs the server address: -address or GRAFT_ADDRESS")
	}
	author, err := parseAuthor(o.author)
	if err != nil {
		return err
	}

	client, err := sdk.Dial(ctx, o.address, dialOptions(target{Address: o.address, Token: o.token, AgentKey: o.agentKey, Storage: o.storage})...)
	if err != nil {
		return err
	}
	registerCloser(ctx, client)

	scratch, err := client.CreateScratch(ctx, sdk.ScratchOptions{
		TTL:           f.ttl,
		DefaultBranch: f.defaultBranch,
		Storage:       o.storage,
	})
	if err != nil {
		return withOperatorHint(err)
	}

	// The initial commit is made through the operations policy, like the
	// initial commit of graft repo create --initial-commit.
	user := sdk.User{ID: pick(o.user, anonymousUser), Username: pick(o.user, anonymousUser), Name: author.Name, Email: author.Email}
	tip, created, err := ensureInitialCommit(ctx, scratch.Git, scratch.DefaultBranch, user, author)
	if err != nil {
		return fmt.Errorf("scratch %s: %w", displayText(scratch.RelativePath), err)
	}

	res := scratchCreateResult{
		Scratch:          scratch.RelativePath,
		Storage:          client.Storage(),
		DefaultBranch:    scratch.DefaultBranch,
		Owner:            scratch.Owner,
		ExpiresAt:        scratch.ExpiresAt.UTC().Format(time.RFC3339),
		InitialCommit:    tip,
		InitialCommitNew: created,
	}
	if o.jsonOut {
		return writeStorageJSON(out, res)
	}
	fmt.Fprintf(out, "created scratch %s on storage %s\n", displayText(res.Scratch), displayText(res.Storage))
	fmt.Fprintf(out, "default branch %s at %s\n", displayText(res.DefaultBranch), res.InitialCommit)
	fmt.Fprintf(out, "owner %s, expires %s\n", res.Owner, res.ExpiresAt)
	return nil
}

// scratchListResult is one row of the JSON output of graft scratch list.
type scratchListResult struct {
	Scratches []scratchListRow `json:"scratches"`
}

// scratchListRow is one scratch of graft scratch list.
type scratchListRow struct {
	Scratch    string `json:"scratch"`
	Storage    string `json:"storage"`
	Owner      string `json:"owner"`
	CreatedAt  string `json:"created_at"`
	ExpiresAt  string `json:"expires_at"`
	TTLSeconds int64  `json:"ttl_seconds"`
	ExpiresIn  string `json:"expires_in"`
}

func scratchList(ctx context.Context, out io.Writer, o *options, args []string) error {
	if len(args) != 0 {
		return usagef("scratch list takes no arguments: %s", scratchSynopsis)
	}
	if o.address == "" {
		return usagef("scratch list needs the server address: -address or GRAFT_ADDRESS")
	}

	client, err := sdk.Dial(ctx, o.address, dialOptions(target{Address: o.address, Token: o.token, AgentKey: o.agentKey, Storage: o.storage})...)
	if err != nil {
		return err
	}
	registerCloser(ctx, client)

	scratches, err := client.ListScratches(ctx, o.storage)
	if err != nil {
		return err
	}

	rows := make([]scratchListRow, 0, len(scratches))
	for _, s := range scratches {
		rows = append(rows, scratchListRow{
			Scratch:    s.RelativePath,
			Storage:    client.Storage(),
			Owner:      s.Owner,
			CreatedAt:  s.CreatedAt.UTC().Format(time.RFC3339),
			ExpiresAt:  s.ExpiresAt.UTC().Format(time.RFC3339),
			TTLSeconds: int64(s.TTL / time.Second),
			ExpiresIn:  time.Until(s.ExpiresAt).Round(time.Second).String(),
		})
	}
	if o.jsonOut {
		return writeStorageJSON(out, scratchListResult{Scratches: rows})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "no scratches")
		return nil
	}
	for _, r := range rows {
		fmt.Fprintf(out, "%s  owner %s  expires %s (%s)\n", displayText(r.Scratch), r.Owner, r.ExpiresAt, r.ExpiresIn)
	}
	return nil
}

func scratchExport(ctx context.Context, out io.Writer, o *options, f *scratchFlags, args []string) error {
	if len(args) != 1 || args[0] == "" {
		return usagef("scratch export takes one scratch: %s", scratchSynopsis)
	}
	if o.address == "" {
		return usagef("scratch export needs the server address: -address or GRAFT_ADDRESS")
	}
	relativePath := args[0]

	client, err := sdk.Dial(ctx, o.address, dialOptions(target{Address: o.address, Token: o.token, AgentKey: o.agentKey, Storage: o.storage})...)
	if err != nil {
		return err
	}
	registerCloser(ctx, client)

	var w io.Writer = out
	var file *os.File
	if f.output != "" && f.output != "-" {
		file, err = os.Create(f.output)
		if err != nil {
			return fmt.Errorf("scratch export: %w", err)
		}
		defer file.Close()
		w = file
	}

	if err := client.Scratch(relativePath).ExportScratch(ctx, f.rev, w); err != nil {
		return err
	}
	if file != nil {
		fmt.Fprintf(out, "exported %s to %s\n", displayText(relativePath), displayText(f.output))
	}
	return nil
}

func scratchPublish(ctx context.Context, out io.Writer, o *options, f *scratchFlags, args []string) error {
	if len(args) != 1 || args[0] == "" {
		return usagef("scratch publish takes one scratch: %s", scratchSynopsis)
	}
	if o.address == "" {
		return usagef("scratch publish needs the server address: -address or GRAFT_ADDRESS")
	}
	relativePath := args[0]

	client, err := sdk.Dial(ctx, o.address, dialOptions(target{Address: o.address, Token: o.token, AgentKey: o.agentKey, Storage: o.storage})...)
	if err != nil {
		return err
	}
	registerCloser(ctx, client)

	key, commit, err := client.Scratch(relativePath).PublishScratch(ctx, f.rev)
	if err != nil {
		return err
	}
	if o.jsonOut {
		return writeStorageJSON(out, map[string]string{"scratch": relativePath, "key": key, "commit": commit})
	}
	fmt.Fprintf(out, "published %s at %s (commit %s)\n", displayText(relativePath), key, shortOID(commit))
	return nil
}

// scratchPromoteResult is the JSON output of graft scratch promote.
type scratchPromoteResult struct {
	Scratch                string `json:"scratch"`
	Promoted               string `json:"promoted"`
	PipelineFile           string `json:"pipeline_file"`
	PipelineBranch         string `json:"pipeline_branch,omitempty"`
	PipelineCommit         string `json:"pipeline_commit,omitempty"`
	PipelineAlreadyPresent bool   `json:"pipeline_already_present,omitempty"`
}

func scratchPromote(ctx context.Context, out io.Writer, o *options, args []string) error {
	if len(args) != 1 || args[0] == "" {
		return usagef("scratch promote takes one scratch: %s", scratchSynopsis)
	}
	if o.address == "" {
		return usagef("scratch promote needs the server address: -address or GRAFT_ADDRESS")
	}
	relativePath := args[0]

	client, err := sdk.Dial(ctx, o.address, dialOptions(target{Address: o.address, Token: o.token, AgentKey: o.agentKey, Storage: o.storage})...)
	if err != nil {
		return err
	}
	registerCloser(ctx, client)

	scratch := client.Scratch(relativePath)
	if err := scratch.PromoteScratch(ctx); err != nil {
		return err
	}

	// The promote flipped the kind; CI is wired next: the repository carries
	// its own pipeline file (repo-carried config), landed on the branch HEAD
	// points to. An error here does not undo the promote: the repo is formal
	// either way, so it is reported with both facts.
	author, err := parseAuthor(o.author)
	if err != nil {
		return err
	}
	user := sdk.User{ID: pick(o.user, anonymousUser), Username: pick(o.user, anonymousUser), Name: author.Name, Email: author.Email}
	wiring, err := wireCI(ctx, scratch, o.address, relativePath, user, author)
	if err != nil {
		return fmt.Errorf("the scratch %s was promoted to a formal repository, but CI was not wired: %w", displayText(relativePath), err)
	}

	if o.jsonOut {
		return writeStorageJSON(out, scratchPromoteResult{
			Scratch:                relativePath,
			Promoted:               "true",
			PipelineFile:           pipelineFileName,
			PipelineBranch:         wiring.Branch,
			PipelineCommit:         wiring.Commit,
			PipelineAlreadyPresent: wiring.AlreadyPresent,
		})
	}
	fmt.Fprintf(out, "promoted %s to a formal repository: it takes the mirror policy from now on\n", displayText(relativePath))
	if wiring.AlreadyPresent {
		fmt.Fprintf(out, "kept %s as-is: the repository already carries its pipeline file\n", pipelineFileName)
	} else {
		fmt.Fprintf(out, "wired CI: %s at %s on %s\n", pipelineFileName, wiring.Commit, displayText(wiring.Branch))
	}
	return nil
}

// scratchSweep archives the expired scratches of the storage through the
// archive lifecycle. It is the "run by hand" counterpart of the
// Temporal job of the deployment: the same runner, the same result. It is an
// operator action.
func scratchSweep(ctx context.Context, out io.Writer, o *options, args []string) error {
	if len(args) != 0 {
		return usagef("scratch sweep takes no arguments: %s", scratchSynopsis)
	}
	if o.address == "" {
		return usagef("scratch sweep needs the server address: -address or GRAFT_ADDRESS")
	}

	result, err := (&scratchsweep.Runner{
		Config: scratchsweep.Config{
			Address: o.address,
			Token:   o.token,
			Storage: o.storage,
		},
	}).Sweep(ctx, scratchsweep.Options{})
	if err != nil {
		return err
	}
	if o.jsonOut {
		return writeStorageJSON(out, map[string]any{
			"scratches": result.Scratches,
			"expired":   result.Expired,
			"archived":  result.Archived,
			"tasks":     result.Tasks,
		})
	}
	if result.Expired == 0 {
		fmt.Fprintf(out, "no expired scratches among %d\n", result.Scratches)
		return nil
	}
	fmt.Fprintf(out, "archived %d of %d expired scratches\n", result.Archived, result.Expired)
	for _, task := range result.Tasks {
		if task.Status == scratchsweep.TaskFailed {
			fmt.Fprintf(out, "%s failed: %s\n", displayText(task.Scratch), task.Error)
		}
	}
	return nil
}
