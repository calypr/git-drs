package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/calypr/git-drs/internal/gitrepo"
	"github.com/calypr/git-drs/internal/globusauth"
	"github.com/calypr/git-drs/internal/lfs"
	"github.com/calypr/git-drs/internal/remoteruntime"
	drsapi "github.com/calypr/syfon/apigen/drs"
)

const globusDestCollectionEnv = "GIT_DRS_GLOBUS_DESTINATION_COLLECTION"

type globusLocator struct {
	Collection string
	Path       string
}

type GlobusDownload struct {
	OID, CachePath string
	Object         *drsapi.DrsObject
	AccessURL      string
	Placeholder    bool
	ObjectsRoot    string
	RepositoryRoot string
}

type globusStagedDownload struct {
	GlobusDownload
	stage string
}

type globusClient interface {
	SubmitTransferItems(context.Context, string, string, []globusauth.TransferItem, string) (string, error)
	WaitForTask(context.Context, string, time.Duration) error
	Close() error
}

var newGlobusClient = func(ctx context.Context) (globusClient, error) { return globusauth.NewClient(ctx) }

func isGlobusURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(u.Scheme, "globus") && u.Host != ""
}

func parseGlobusURL(raw string) (globusLocator, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "globus") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return globusLocator{}, fmt.Errorf("invalid Globus access URL %q; expected globus://<collection-id>/<path>", raw)
	}
	decodedPath, err := url.PathUnescape(strings.TrimSpace(u.EscapedPath()))
	if err != nil {
		return globusLocator{}, fmt.Errorf("invalid Globus access URL %q: %w", raw, err)
	}
	if decodedPath == "" || strings.ContainsAny(decodedPath, "\x00\\") {
		return globusLocator{}, fmt.Errorf("invalid Globus access URL %q; source path contains invalid characters", raw)
	}
	for _, part := range strings.Split(decodedPath, "/") {
		if part == ".." {
			return globusLocator{}, fmt.Errorf("invalid Globus access URL %q; source path contains traversal", raw)
		}
	}
	p := path.Clean("/" + strings.TrimPrefix(decodedPath, "/"))
	if p == "/" || p == "." {
		return globusLocator{}, fmt.Errorf("invalid Globus access URL %q; source path is required", raw)
	}
	return globusLocator{Collection: u.Host, Path: p}, nil
}

func globusDestinationForCachePath(ctx context.Context, drsCtx *remoteruntime.GitContext, sourceCollection, cachePath string, roots ...string) (globusLocator, error) {
	collection, repositoryPath, err := resolveGlobusDestination(drsCtx, sourceCollection)
	if err != nil {
		return globusLocator{}, err
	}
	objectsRoot := ""
	if len(roots) > 0 {
		objectsRoot = roots[0]
	}
	repositoryRoot := ""
	if len(roots) > 1 {
		repositoryRoot = roots[1]
	}
	if drsCtx != nil {
		if objectsRoot == "" {
			objectsRoot = drsCtx.LFSObjectsRoot
		}
		if repositoryRoot == "" {
			repositoryRoot = drsCtx.RepositoryRoot
		}
	}
	if objectsRoot == "" {
		objectsRoot, err = lfs.ResolveObjectsRoot(ctx)
		if err != nil {
			return globusLocator{}, fmt.Errorf("resolve Globus LFS objects root: %w", err)
		}
	}
	if repositoryRoot == "" {
		repositoryRoot, err = gitrepo.GitTopLevel()
		if err != nil {
			return globusLocator{}, fmt.Errorf("resolve Globus repository root: %w", err)
		}
	}
	objectsRoot, err = filepath.Abs(objectsRoot)
	if err != nil {
		return globusLocator{}, fmt.Errorf("resolve Globus object root: %w", err)
	}
	repositoryRoot, err = filepath.Abs(repositoryRoot)
	if err != nil {
		return globusLocator{}, fmt.Errorf("resolve Globus repository root: %w", err)
	}
	clean, err := filepath.Abs(filepath.Clean(cachePath))
	if err != nil {
		return globusLocator{}, fmt.Errorf("resolve Globus cache path: %w", err)
	}
	objectRel, err := filepath.Rel(objectsRoot, clean)
	if err != nil || objectRel == "." || !filepath.IsLocal(objectRel) {
		return globusLocator{}, fmt.Errorf("Globus destination must be inside canonical LFS objects root %s", objectsRoot)
	}
	rel, err := filepath.Rel(repositoryRoot, clean)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return globusLocator{}, fmt.Errorf("canonical LFS objects root is not representable beneath Globus repository root %s", repositoryRoot)
	}
	return globusLocator{Collection: collection, Path: path.Join(repositoryPath, filepath.ToSlash(rel))}, nil
}

func globusStorageRepresentationError(objectsRoot, repositoryRoot string) error {
	objectsRoot, err := filepath.Abs(objectsRoot)
	if err != nil {
		return fmt.Errorf("resolve Globus object root: %w", err)
	}
	repositoryRoot, err = filepath.Abs(repositoryRoot)
	if err != nil {
		return fmt.Errorf("resolve Globus repository root: %w", err)
	}
	rel, err := filepath.Rel(repositoryRoot, objectsRoot)
	if err != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("canonical LFS objects root %s is outside Globus repository root %s", objectsRoot, repositoryRoot)
	}
	return nil
}

func resolveGlobusDestination(drsCtx *remoteruntime.GitContext, sourceCollection string) (string, string, error) {
	if drsCtx != nil && drsCtx.AllowedGlobusSources != nil {
		source := strings.ToLower(strings.TrimSpace(sourceCollection))
		allowed := false
		for _, candidate := range drsCtx.AllowedGlobusSources {
			if source == candidate {
				allowed = true
				break
			}
		}
		if !allowed {
			return "", "", fmt.Errorf("source_collection_disallowed: Globus source collection %q is not permitted by repository policy", sourceCollection)
		}
	}
	collection := strings.TrimSpace(os.Getenv(globusDestCollectionEnv))
	if collection == "" {
		if drsCtx != nil {
			collection = drsCtx.GlobusCollections[strings.ToLower(strings.TrimSpace(sourceCollection))]
			if collection == "" {
				collection = drsCtx.GlobusDefaultDestination
			}
		}
		if strings.TrimSpace(collection) == "" {
			return "", "", fmt.Errorf("destination_collection_unmapped: no Globus destination configured for source collection %q; set %s, globus-collection, or globus-default-destination", sourceCollection, globusDestCollectionEnv)
		}
	}
	collection = strings.TrimSpace(collection)
	repositoryPath := "/"
	if drsCtx != nil {
		if configured := strings.TrimSpace(drsCtx.GlobusDestinationPaths[strings.ToLower(collection)]); configured != "" {
			repositoryPath = configured
		}
	}
	repositoryPath, err := normalizeGlobusRepositoryPath(repositoryPath)
	if err != nil {
		return "", "", err
	}
	return collection, repositoryPath, nil
}

func normalizeGlobusRepositoryPath(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "/", nil
	}
	if !strings.HasPrefix(raw, "/") || strings.Contains(raw, "\\") {
		return "", fmt.Errorf("destination_repository_path_invalid: Globus repository path %q must be collection-absolute", raw)
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", fmt.Errorf("destination_repository_path_invalid: Globus repository path %q contains traversal", raw)
		}
	}
	return path.Clean(raw), nil
}

func DownloadGlobusBatch(ctx context.Context, drsCtx *remoteruntime.GitContext, downloads []GlobusDownload) error {
	type groupKey struct{ source, destination string }
	type group struct {
		items     []globusauth.TransferItem
		downloads []globusStagedDownload
	}
	groups := map[groupKey]*group{}
	seen := make(map[string]struct{}, len(downloads))
	var stagePaths []string
	retainStages := false
	defer func() {
		if retainStages {
			return
		}
		for _, stagePath := range stagePaths {
			_ = os.Remove(stagePath)
		}
	}()
	for _, download := range downloads {
		if _, ok := seen[download.CachePath]; ok {
			continue
		}
		seen[download.CachePath] = struct{}{}
		src, err := parseGlobusURL(download.AccessURL)
		if err != nil {
			return err
		}
		var roots []string
		if download.ObjectsRoot != "" || download.RepositoryRoot != "" {
			roots = []string{download.ObjectsRoot, download.RepositoryRoot}
		}
		dst, err := globusDestinationForCachePath(ctx, drsCtx, src.Collection, download.CachePath, roots...)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(download.CachePath), 0o755); err != nil {
			return err
		}
		// A completed cache object is authoritative only when its SHA-256 can be
		// checked. Reuse it directly so a later task failure cannot displace it.
		if globusHasUsableSHA256(download.OID, download.Object, download.Placeholder) &&
			verifyGlobusDownload(download.CachePath, download.OID, download.Object, download.Placeholder) == nil {
			continue
		}
		stage, err := os.CreateTemp(filepath.Dir(download.CachePath), ".git-drs-globus-*")
		if err != nil {
			return err
		}
		stagePath := stage.Name()
		stagePaths = append(stagePaths, stagePath)
		if err := stage.Close(); err != nil {
			return err
		}
		if err := os.Remove(stagePath); err != nil {
			return err
		}
		dst.Path = path.Join(path.Dir(dst.Path), filepath.Base(stagePath))
		key := groupKey{source: src.Collection, destination: dst.Collection}
		if groups[key] == nil {
			groups[key] = &group{}
		}
		// Globus collection checksum capabilities are not advertised here, so rely
		// on Globus verification in transit and authoritative DRS checks locally.
		groups[key].items = append(groups[key].items, globusauth.TransferItem{SourcePath: src.Path, DestinationPath: dst.Path})
		groups[key].downloads = append(groups[key].downloads, globusStagedDownload{GlobusDownload: download, stage: stagePath})
	}
	if len(groups) == 0 {
		return nil
	}
	client, err := newGlobusClient(ctx)
	if err != nil {
		return err
	}
	defer client.Close()
	for key, group := range groups {
		taskID, err := client.SubmitTransferItems(ctx, key.source, key.destination, group.items, "git-drs pull")
		if err != nil {
			return err
		}
		if err := client.WaitForTask(ctx, taskID, 0); err != nil {
			// A canceled wait may leave the remote task writing to these isolated
			// paths. Keep them out of the cache and avoid deleting them underneath
			// the task; verified snapshots are published separately below.
			retainStages = ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
			// A failed wait can still leave complete peer files at the temporary
			// destinations. Recover only files with a usable authoritative SHA-256;
			// copy each verified result to an isolated snapshot before publication,
			// since a canceled Globus task may still be writing to its stage path.
			if recoveryErr := recoverCompletedGlobusDownloads(group.downloads); recoveryErr != nil {
				return errors.Join(err, fmt.Errorf("recover completed Globus downloads: %w", recoveryErr))
			}
			return err
		}
		if err := promoteSuccessfulGlobusDownloads(group.downloads); err != nil {
			return err
		}
	}
	return nil
}

func promoteSuccessfulGlobusDownloads(downloads []globusStagedDownload) error {
	verified := make([]globusStagedDownload, 0, len(downloads))
	var failures []error
	for _, download := range downloads {
		if err := verifyGlobusDownload(download.stage, download.OID, download.Object, download.Placeholder); err != nil {
			return fmt.Errorf("verify Globus download for %s: %w", download.OID, err)
		}
		verified = append(verified, download)
	}
	for _, download := range verified {
		if err := os.Rename(download.stage, download.CachePath); err != nil {
			failures = append(failures, fmt.Errorf("promote Globus download for %s: %w", download.OID, err))
		}
	}
	return errors.Join(failures...)
}

func recoverCompletedGlobusDownloads(downloads []globusStagedDownload) error {
	var failures []error
	for _, download := range downloads {
		if !globusHasUsableSHA256(download.OID, download.Object, download.Placeholder) {
			continue
		}
		source, err := os.Open(download.stage)
		if err != nil {
			// Missing stage files are expected for peers that did not complete.
			if !os.IsNotExist(err) {
				failures = append(failures, fmt.Errorf("open completed Globus stage for %s: %w", download.OID, err))
			}
			continue
		}
		snapshot, err := os.CreateTemp(filepath.Dir(download.CachePath), ".git-drs-globus-recovery-*")
		if err != nil {
			source.Close()
			failures = append(failures, fmt.Errorf("create Globus recovery snapshot for %s: %w", download.OID, err))
			continue
		}
		snapshotPath := snapshot.Name()
		defer os.Remove(snapshotPath)
		_, copyErr := io.Copy(snapshot, source)
		closeSourceErr := source.Close()
		closeSnapshotErr := snapshot.Close()
		if copyErr != nil || closeSourceErr != nil || closeSnapshotErr != nil {
			// A concurrently changing or incomplete stage is discarded. It is not
			// safe to replace a prior cache object with this snapshot.
			continue
		}
		if err := verifyGlobusDownload(snapshotPath, download.OID, download.Object, download.Placeholder); err != nil {
			continue
		}
		if err := os.Chmod(snapshotPath, 0o644); err != nil {
			failures = append(failures, fmt.Errorf("set Globus recovery snapshot mode for %s: %w", download.OID, err))
			continue
		}
		if err := os.Rename(snapshotPath, download.CachePath); err != nil {
			failures = append(failures, fmt.Errorf("promote recovered Globus download for %s: %w", download.OID, err))
		}
	}
	return errors.Join(failures...)
}
