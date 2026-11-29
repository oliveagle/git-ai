// Package scratch implements the ScratchService: the temporary repositories
// of the storage with a UUID name and a short life (doc/graft/PLAN17.md). A
// scratch repository is a normal repository of the storage core, born
// kind='scratch' with an expiry; an agent creates one, works in it like any
// repository, and exports it when it is done, and an operator publishes it to
// the object store or promotes it to a formal repository.
package scratch

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/feder-cr/git-ai/internal/git"
	"github.com/feder-cr/git-ai/internal/git/gitcmd"
	"github.com/feder-cr/git-ai/internal/gitaly/repoutil"
	"github.com/feder-cr/git-ai/internal/gitaly/service"
	"github.com/feder-cr/git-ai/internal/gitaly/storage"
	"github.com/feder-cr/git-ai/internal/graft/corestore"
	"github.com/feder-cr/git-ai/internal/graft/corestore/gitops"
	"github.com/feder-cr/git-ai/internal/graft/identity"
	"github.com/feder-cr/git-ai/internal/structerr"
	"github.com/feder-cr/git-ai/proto/go/gitalypb"
	"github.com/feder-cr/git-ai/streamio"
)

// maxScratchTTL is the longest life a scratch repository may be given. An
// agent could otherwise create a scratch repository with a life of a century
// and work forever without a mirror (a scratch repository is exempt from the
// mirror policy): the cap keeps a scratch repository temporary.
const maxScratchTTL = 7 * 24 * time.Hour

// server implements the ScratchService.
type server struct {
	gitalypb.UnimplementedScratchServiceServer
	deps *service.Dependencies
}

// NewServer creates a new instance of the ScratchService server.
func NewServer(deps *service.Dependencies) gitalypb.ScratchServiceServer {
	return &server{deps: deps}
}

// CreateScratch creates a scratch repository: a repository whose relative
// path is a UUID, born kind='scratch' with an expiry, registered in the
// storage core with a first changeset holding its HEAD. The initial commit is
// made by the client afterwards, like graft repo create --initial-commit.
func (s *server) CreateScratch(ctx context.Context, req *gitalypb.CreateScratchRequest) (*gitalypb.CreateScratchResponse, error) {
	if s.deps.GraftStorage == nil {
		return nil, structerr.NewFailedPrecondition("the storage core is off: a scratch repository needs the storage core")
	}

	storageName := strings.TrimSpace(req.GetStorage())
	if storageName == "" {
		if len(s.deps.Cfg.Storages) == 0 {
			return nil, structerr.NewFailedPrecondition("the server has no storage to create the scratch repository on")
		}
		storageName = s.deps.Cfg.Storages[0].Name
	}

	defaultBranch := strings.TrimPrefix(req.GetDefaultBranch(), "refs/heads/")
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	if !validBranchName(defaultBranch) {
		return nil, structerr.NewInvalidArgument("invalid default branch %q", defaultBranch)
	}

	ttl := time.Duration(req.GetTtlSeconds()) * time.Second
	if ttl < 0 {
		return nil, structerr.NewInvalidArgument("a scratch repository cannot expire in the past: ttl_seconds %d", req.GetTtlSeconds())
	}
	if ttl > maxScratchTTL {
		return nil, structerr.NewInvalidArgument("a scratch repository lives at most %s, not %s", maxScratchTTL, ttl)
	}

	relativePath := uuid.NewString() + ".git"
	repo := &gitalypb.Repository{
		StorageName:  storageName,
		RelativePath: relativePath,
		GlRepository: "graft:" + storageName + "/" + relativePath,
	}

	// Create the local repository with the reftable backend, as the gate
	// requires of every repository of the authoritative storage mode
	// (REFTABLE RULE), and set its HEAD to the default branch.
	ctx = gitcmd.ContextWithReferenceBackend(ctx, git.ReferenceBackendReftables)
	if err := repoutil.Create(
		ctx,
		s.deps.Logger,
		s.deps.StorageLocator,
		s.deps.GitCmdFactory,
		s.deps.CatfileCache,
		s.deps.TransactionManager,
		s.deps.RepositoryCounter,
		repo,
		func(*gitalypb.Repository) error { return nil },
		repoutil.WithBranchName(defaultBranch),
		repoutil.WithReferenceBackend(git.ReferenceBackendReftables),
		repoutil.WithObjectHash(git.ObjectHashSHA1),
	); err != nil {
		return nil, structerr.NewInternal("creating the scratch repository: %w", err)
	}

	// Register the repository in the storage core, born a scratch repository,
	// with a first changeset holding its HEAD, and write the local watermark
	// so that the catch-up recognizes the local copy.
	local := s.deps.LocalRepositoryFactory.Build(repo)
	objectHash, err := local.ObjectHash(ctx)
	if err != nil {
		return nil, structerr.NewInternal("object format: %w", err)
	}
	refs, err := gitops.ReadRefs(ctx, local)
	if err != nil {
		return nil, structerr.NewInternal("read references: %w", err)
	}
	head, ok := refs["HEAD"]
	if !ok {
		return nil, structerr.NewInternal("the created repository has no HEAD")
	}

	actor := identity.Actor(ctx, "unknown")
	registered, _, err := s.deps.GraftStorage.Meta.RegisterRepository(ctx, corestore.KeyOf(repo), objectHash.Format, corestore.InitialState{
		Kind:         "scratch",
		ScratchOwner: actor,
		ScratchTTL:   ttl,
		Changeset: &corestore.ChangesetInput{
			Updates:   []corestore.RefUpdate{{Name: "HEAD", Expect: corestore.ExpectValue, New: head}},
			Operation: "create_scratch",
			Actor:     actor,
			NodeID:    s.deps.GraftStorage.NodeID,
		},
	})
	if errors.Is(err, corestore.ErrRepositoryExists) {
		return nil, structerr.NewAlreadyExists("the scratch repository exists already")
	}
	if err != nil {
		return nil, structerr.NewInternal("storage core: register the scratch repository: %w", err)
	}

	if path, err := s.deps.StorageLocator.GetRepoPath(ctx, repo, storage.WithRepositoryVerificationSkipped()); err == nil {
		// The repository is registered: without a watermark the next catch-up
		// replaces the local copy by a hydrated one, so the creation still
		// succeeded. A failure is logged, not returned.
		if err := gitops.WriteWatermark(path, corestore.Watermark{RepoID: registered.ID, Seq: registered.HeadSeq}); err != nil {
			s.deps.Logger.WithError(err).WarnContext(ctx, "scratch: writing the watermark of a created repository")
		}
	}

	return &gitalypb.CreateScratchResponse{
		Repository:    repo,
		RelativePath:  relativePath,
		DefaultBranch: defaultBranch,
		ExpiresAt:     registered.ExpiresAt.UTC().Format(time.RFC3339),
		Owner:         registered.ScratchOwner,
	}, nil
}

// ListScratches lists the scratch repositories of the storage and how long
// until each one expires.
func (s *server) ListScratches(ctx context.Context, req *gitalypb.ListScratchesRequest) (*gitalypb.ListScratchesResponse, error) {
	if s.deps.GraftStorage == nil {
		return nil, structerr.NewFailedPrecondition("the storage core is off")
	}

	repos, err := s.deps.GraftStorage.Meta.ListScratches(ctx, req.GetStorage())
	if err != nil {
		return nil, structerr.NewInternal("storage core: list the scratch repositories: %w", err)
	}

	scratches := make([]*gitalypb.ScratchRepository, 0, len(repos))
	for _, r := range repos {
		scratches = append(scratches, &gitalypb.ScratchRepository{
			RelativePath: r.Key.RelativePath,
			Owner:        r.ScratchOwner,
			CreatedAt:    r.CreatedAt.UTC().Format(time.RFC3339),
			ExpiresAt:    r.ExpiresAt.UTC().Format(time.RFC3339),
			TtlSeconds:   int64(r.ExpiresAt.Sub(r.CreatedAt).Seconds()),
		})
	}
	return &gitalypb.ListScratchesResponse{Scratches: scratches}, nil
}

// ExportScratch streams a tar archive of a revision of a repository: the
// bytes `git archive --format=tar <revision>` writes.
func (s *server) ExportScratch(req *gitalypb.ExportScratchRequest, stream gitalypb.ScratchService_ExportScratchServer) error {
	ctx := stream.Context()
	revision := strings.TrimSpace(req.GetRevision())
	if revision == "" {
		revision = "HEAD"
	}
	if err := git.ValidateRevision([]byte(revision)); err != nil {
		return structerr.NewInvalidArgument("invalid revision: %w", err)
	}

	repo := s.deps.LocalRepositoryFactory.Build(req.GetRepository())
	commit, err := repo.ResolveRevision(ctx, git.Revision(revision+"^{commit}"))
	if err != nil {
		return structerr.NewInvalidArgument("revision %q does not name a commit: %w", revision, err)
	}

	archiveCommand, err := repo.Exec(ctx, gitcmd.Command{
		Name:  "archive",
		Flags: []gitcmd.Option{gitcmd.ValueFlag{Name: "--format", Value: "tar"}},
		Args:  []string{commit.String()},
	}, gitcmd.WithSetupStdout())
	if err != nil {
		return structerr.NewInternal("starting the archive: %w", err)
	}

	writer := streamio.NewWriter(func(p []byte) error {
		return stream.Send(&gitalypb.ExportScratchResponse{Data: p})
	})
	if _, err := io.Copy(writer, archiveCommand); err != nil {
		return structerr.NewInternal("streaming the archive: %w", err)
	}
	return archiveCommand.Wait()
}

// PublishScratch uploads the tar archive of a revision of a scratch
// repository to the object store of the storage core, under a key that names
// the repository and the commit, and returns the key. It is the
// artifact-repository step (doc/graft/PLAN17.md).
func (s *server) PublishScratch(ctx context.Context, req *gitalypb.PublishScratchRequest) (*gitalypb.PublishScratchResponse, error) {
	if s.deps.GraftStorage == nil || s.deps.GraftStorage.Blobs == nil {
		return nil, structerr.NewFailedPrecondition("the storage core is off: there is no object store to publish to")
	}

	record, err := s.deps.GraftStorage.Meta.GetRepository(ctx, corestore.KeyOf(req.GetRepository()))
	switch {
	case errors.Is(err, corestore.ErrRepositoryNotFound):
		return nil, structerr.NewNotFound("the repository %s is not known to the storage core", req.GetRepository().GetRelativePath())
	case err != nil:
		return nil, structerr.NewUnavailable("storage core: read the repository: %w", err)
	case record.Kind != "scratch":
		return nil, structerr.NewFailedPrecondition("the repository %s is not a scratch repository: publish the artifacts of a scratch repository, and promote it once it is done", req.GetRepository().GetRelativePath())
	}

	revision := strings.TrimSpace(req.GetRevision())
	if revision == "" {
		revision = "HEAD"
	}
	if err := git.ValidateRevision([]byte(revision)); err != nil {
		return nil, structerr.NewInvalidArgument("invalid revision: %w", err)
	}

	repo := s.deps.LocalRepositoryFactory.Build(req.GetRepository())
	commit, err := repo.ResolveRevision(ctx, git.Revision(revision+"^{commit}"))
	if err != nil {
		return nil, structerr.NewInvalidArgument("revision %q does not name a commit: %w", revision, err)
	}

	archiveCommand, err := repo.Exec(ctx, gitcmd.Command{
		Name:  "archive",
		Flags: []gitcmd.Option{gitcmd.ValueFlag{Name: "--format", Value: "tar"}},
		Args:  []string{commit.String()},
	}, gitcmd.WithSetupStdout())
	if err != nil {
		return nil, structerr.NewInternal("starting the archive: %w", err)
	}

	key := "artifacts/" + req.GetRepository().GetRelativePath() + "/" + commit.String() + ".tar"
	if err := s.deps.GraftStorage.PutArtifact(ctx, key, archiveCommand); err != nil {
		if errors.Is(err, corestore.ErrBlobExists) {
			// The archive of this commit was published already: the key is
			// the artifact, and the object is left unchanged.
			return &gitalypb.PublishScratchResponse{Key: key, Commit: commit.String()}, nil
		}
		return nil, structerr.NewInternal("publishing the archive: %w", err)
	}
	if err := archiveCommand.Wait(); err != nil {
		return nil, structerr.NewInternal("finishing the archive: %w", err)
	}

	return &gitalypb.PublishScratchResponse{Key: key, Commit: commit.String()}, nil
}

// PromoteScratch takes a scratch repository out of the scratch lifecycle: its
// kind becomes 'formal', its expiry clears, and the mirror policy applies to
// it from then on.
func (s *server) PromoteScratch(ctx context.Context, req *gitalypb.PromoteScratchRequest) (*gitalypb.PromoteScratchResponse, error) {
	if s.deps.GraftStorage == nil {
		return nil, structerr.NewFailedPrecondition("the storage core is off")
	}

	_, err := s.deps.GraftStorage.Meta.PromoteScratch(ctx, corestore.KeyOf(req.GetRepository()))
	switch {
	case errors.Is(err, corestore.ErrRepositoryNotFound):
		return nil, structerr.NewNotFound("the repository %s is not known to the storage core", req.GetRepository().GetRelativePath())
	case errors.Is(err, corestore.ErrRepositoryNotScratch):
		return nil, structerr.NewFailedPrecondition("the repository %s is not a scratch repository", req.GetRepository().GetRelativePath())
	case err != nil:
		return nil, structerr.NewInternal("storage core: promote the scratch repository: %w", err)
	}

	return &gitalypb.PromoteScratchResponse{
		Repository:   req.GetRepository(),
		RelativePath: req.GetRepository().GetRelativePath(),
	}, nil
}

// validBranchName reports whether name is a valid branch name, as git
// check-ref-format --branch decides it: a valid reference name below
// refs/heads/ that is not HEAD and does not start with a dash.
func validBranchName(name string) bool {
	return name != "" && name != "HEAD" && !strings.HasPrefix(name, "-") &&
		git.ValidateReference("refs/heads/"+name) == nil
}
