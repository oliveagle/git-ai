package sdk

import (
	"context"
	"errors"
	"io"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/feder-cr/git-ai/proto/go/gitalypb"
)

// ScratchOptions are the arguments of CreateScratch.
type ScratchOptions struct {
	// TTL is how long the scratch lives, from its creation. Zero
	// takes the server's default (doc/graft/PLAN17.md).
	TTL time.Duration
	// DefaultBranch is the branch that HEAD of the new scratch points to.
	// Empty takes "main".
	DefaultBranch string
	// Storage is the storage the scratch is created on. Empty
	// takes the server's first storage.
	Storage string
}

// Scratch is one scratch of the storage: a temporary workspace with a bare
// UUID name — never a .git name — a short life and no mirror requirement —
// never a formal repository (doc/graft/PLAN17.md).
type Scratch struct {
	// Git is the git handle to the scratch: a scratch's technical under-
	// the-hood is a git repository the storage core tracks, and an agent
	// lands changes on it — the handle, not the name, is what an agent
	// lands changes through.
	Git *Repo
	// RelativePath is the scratch's path relative to its storage.
	RelativePath string
	// Owner is the identity that created the scratch.
	Owner string
	// CreatedAt is when the scratch was created.
	CreatedAt time.Time
	// ExpiresAt is when the scratch is swept.
	ExpiresAt time.Time
	// TTL is how long the scratch lives.
	TTL time.Duration
	// DefaultBranch is the branch HEAD points to.
	DefaultBranch string
}

// CreateScratch creates a scratch on the server: a temporary workspace
// whose name is a bare UUID, born with an expiry. An agent may call it; a
// scratch is never a formal repository (doc/graft/PLAN17.md).
func (c *Client) CreateScratch(ctx context.Context, opts ScratchOptions) (*Scratch, error) {
	resp, err := gitalypb.NewScratchServiceClient(c.conn).CreateScratch(ctx, &gitalypb.CreateScratchRequest{
		Storage:       opts.Storage,
		TtlSeconds:    int64(opts.TTL / time.Second),
		DefaultBranch: opts.DefaultBranch,
	})
	if err != nil {
		return nil, err
	}

	expiresAt, err := time.Parse(time.RFC3339, resp.GetExpiresAt())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "the server returned an invalid expiry %q: %v", resp.GetExpiresAt(), err)
	}
	createdAt := expiresAt.Add(-opts.TTL)
	if opts.TTL <= 0 {
		// With the server default the expiry alone does not tell the creation
		// time; it is returned without a creation time.
		createdAt = time.Time{}
	}

	return &Scratch{
		Git:           c.Repo(resp.GetRelativePath()),
		RelativePath:  resp.GetRelativePath(),
		Owner:         resp.GetOwner(),
		CreatedAt:     createdAt,
		ExpiresAt:     expiresAt,
		DefaultBranch: resp.GetDefaultBranch(),
	}, nil
}

// ListScratches lists the scratches of the storage (of every storage when
// storage is empty) and how long until each one expires.
func (c *Client) ListScratches(ctx context.Context, storage string) ([]Scratch, error) {
	resp, err := gitalypb.NewScratchServiceClient(c.conn).ListScratches(ctx, &gitalypb.ListScratchesRequest{Storage: storage})
	if err != nil {
		return nil, err
	}

	scratches := make([]Scratch, 0, len(resp.GetScratches()))
	for _, s := range resp.GetScratches() {
		createdAt, err := time.Parse(time.RFC3339, s.GetCreatedAt())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "the server returned an invalid creation time %q: %v", s.GetCreatedAt(), err)
		}
		expiresAt, err := time.Parse(time.RFC3339, s.GetExpiresAt())
		if err != nil {
			return nil, status.Errorf(codes.Internal, "the server returned an invalid expiry %q: %v", s.GetExpiresAt(), err)
		}
		scratches = append(scratches, Scratch{
			Git:          c.Repo(s.GetRelativePath()),
			RelativePath: s.GetRelativePath(),
			Owner:        s.GetOwner(),
			CreatedAt:    createdAt,
			ExpiresAt:    expiresAt,
			TTL:          expiresAt.Sub(createdAt),
		})
	}
	return scratches, nil
}

// ExportScratch writes the tar archive of a revision of the scratch to w:
// the bytes `git archive --format=tar <revision>` writes. An empty revision
// takes the default branch.
func (r *Repo) ExportScratch(ctx context.Context, revision string, w io.Writer) error {
	stream, err := gitalypb.NewScratchServiceClient(r.client.conn).ExportScratch(ctx, &gitalypb.ExportScratchRequest{
		Repository: r.repository(),
		Revision:   revision,
	})
	if err != nil {
		return err
	}

	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := w.Write(msg.GetData()); err != nil {
			return err
		}
	}
}

// PublishScratch uploads the tar archive of a revision of the scratch to
// the object store of the storage core, under a key that names the scratch
// and the commit, and returns the key and the commit. An empty revision
// takes the default branch. Publishing is an operator action.
func (r *Repo) PublishScratch(ctx context.Context, revision string) (key, commit string, err error) {
	resp, err := gitalypb.NewScratchServiceClient(r.client.conn).PublishScratch(ctx, &gitalypb.PublishScratchRequest{
		Repository: r.repository(),
		Revision:   revision,
	})
	if err != nil {
		return "", "", err
	}
	return resp.GetKey(), resp.GetCommit(), nil
}

// PromoteScratch takes the scratch out of the scratch lifecycle:
// its kind becomes formal, its expiry clears, and the mirror policy applies
// to it from then on. Promoting is an operator action.
func (r *Repo) PromoteScratch(ctx context.Context) error {
	_, err := gitalypb.NewScratchServiceClient(r.client.conn).PromoteScratch(ctx, &gitalypb.PromoteScratchRequest{
		Repository: r.repository(),
	})
	return err
}
