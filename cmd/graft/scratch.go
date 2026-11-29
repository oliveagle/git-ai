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
       graft scratch export REPO [--rev REV] -o FILE
       graft scratch publish REPO [--rev REV] [--json]
       graft scratch promote REPO [--json]
       graft scratch sweep [--json]`

// scratchUsage lists the subcommands of graft scratch.
const scratchUsage = "scratch requires a subcommand: create, list, export, publish, promote, sweep (" + scratchSynopsis + ")"

// scratchHelp explains graft scratch below its synopsis.
const scratchHelp = `Scratch repositories are temporary: their name is a UUID, they expire after
a short life, and they are swept away (doc/graft/PLAN17.md). An agent works in
one like any repository; an operator exports it, publishes it to the object
store, or promotes it to a formal repository.

- create makes a scratch repository (a UUID name, the default branch set) and
  its initial commit (README.md), like graft repo create --initial-commit. It
  needs the server address; with an agent key an agent may create one too.
- list shows the scratch repositories, their owner, and when they expire.
- export REPO streams the tar archive of a revision (default: the default
  branch) to -o FILE, or to stdout without -o.
- publish REPO uploads that archive to the object store of the storage core
  and prints the key: the artifact-repository step. It is an operator action.
- promote REPO takes a scratch repository out of the scratch lifecycle: its
  kind becomes formal, its expiry clears, and the mirror policy applies to it
  from then on. It is an operator action.
- sweep archives the expired scratch repositories through the archive
  lifecycle: a swept scratch repository is purged by the archive, never
  deleted directly. It is the job the worker runs on a schedule, callable by
  hand. It is an operator action.`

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
			fs.DurationVar(&f.ttl, "ttl", 0, "how long the scratch repository lives (default: the server's, 24h; at most 7 days)")
			fs.StringVar(&f.defaultBranch, "default-branch", "main", "the branch HEAD of a new scratch repository points to")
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
	Repository       string `json:"repository"`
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
	tip, created, err := ensureInitialCommit(ctx, scratch.Repo, scratch.DefaultBranch, user, author)
	if err != nil {
		return fmt.Errorf("scratch repository %s: %w", displayText(scratch.RelativePath), err)
	}

	res := scratchCreateResult{
		Repository:       scratch.RelativePath,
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
	fmt.Fprintf(out, "created scratch repository %s on storage %s\n", displayText(res.Repository), displayText(res.Storage))
	fmt.Fprintf(out, "default branch %s at %s\n", displayText(res.DefaultBranch), res.InitialCommit)
	fmt.Fprintf(out, "owner %s, expires %s\n", res.Owner, res.ExpiresAt)
	return nil
}

// scratchListResult is one row of the JSON output of graft scratch list.
type scratchListResult struct {
	Repositories []scratchListRow `json:"repositories"`
}

// scratchListRow is one scratch repository of graft scratch list.
type scratchListRow struct {
	Repository string `json:"repository"`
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
			Repository: s.RelativePath,
			Storage:    client.Storage(),
			Owner:      s.Owner,
			CreatedAt:  s.CreatedAt.UTC().Format(time.RFC3339),
			ExpiresAt:  s.ExpiresAt.UTC().Format(time.RFC3339),
			TTLSeconds: int64(s.TTL / time.Second),
			ExpiresIn:  time.Until(s.ExpiresAt).Round(time.Second).String(),
		})
	}
	if o.jsonOut {
		return writeStorageJSON(out, scratchListResult{Repositories: rows})
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "no scratch repositories")
		return nil
	}
	for _, r := range rows {
		fmt.Fprintf(out, "%s  owner %s  expires %s (%s)\n", displayText(r.Repository), r.Owner, r.ExpiresAt, r.ExpiresIn)
	}
	return nil
}

func scratchExport(ctx context.Context, out io.Writer, o *options, f *scratchFlags, args []string) error {
	if len(args) != 1 || args[0] == "" {
		return usagef("scratch export takes one repository path: %s", scratchSynopsis)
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

	if err := client.Repo(relativePath).ExportScratch(ctx, f.rev, w); err != nil {
		return err
	}
	if file != nil {
		fmt.Fprintf(out, "exported %s to %s\n", displayText(relativePath), displayText(f.output))
	}
	return nil
}

func scratchPublish(ctx context.Context, out io.Writer, o *options, f *scratchFlags, args []string) error {
	if len(args) != 1 || args[0] == "" {
		return usagef("scratch publish takes one repository path: %s", scratchSynopsis)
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

	key, commit, err := client.Repo(relativePath).PublishScratch(ctx, f.rev)
	if err != nil {
		return err
	}
	if o.jsonOut {
		return writeStorageJSON(out, map[string]string{"repository": relativePath, "key": key, "commit": commit})
	}
	fmt.Fprintf(out, "published %s at %s (commit %s)\n", displayText(relativePath), key, shortOID(commit))
	return nil
}

func scratchPromote(ctx context.Context, out io.Writer, o *options, args []string) error {
	if len(args) != 1 || args[0] == "" {
		return usagef("scratch promote takes one repository path: %s", scratchSynopsis)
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

	if err := client.Repo(relativePath).PromoteScratch(ctx); err != nil {
		return err
	}
	if o.jsonOut {
		return writeStorageJSON(out, map[string]string{"repository": relativePath, "promoted": "true"})
	}
	fmt.Fprintf(out, "promoted %s to a formal repository: it takes the mirror policy from now on\n", displayText(relativePath))
	return nil
}

// scratchSweep archives the expired scratch repositories of the storage
// through the archive lifecycle. It is the "run by hand" counterpart of the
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
		fmt.Fprintf(out, "no expired scratch repositories among %d\n", result.Scratches)
		return nil
	}
	fmt.Fprintf(out, "archived %d of %d expired scratch repositories\n", result.Archived, result.Expired)
	for _, task := range result.Tasks {
		if task.Status == scratchsweep.TaskFailed {
			fmt.Fprintf(out, "%s failed: %s\n", displayText(task.Repository), task.Error)
		}
	}
	return nil
}
