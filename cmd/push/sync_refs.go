package push

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/url"
	"strings"

	remoteruntime "github.com/calypr/git-drs/pkg/remote"
)

type syncRefState struct {
	LocalRef  string
	RemoteRef string
	TargetOID string
	AckRef    string
	AckOID    string
}

func resolveSyncRefState(ctx context.Context, remote string, storage *remoteruntime.GitContext) (syncRefState, error) {
	localRef, err := gitOutput(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || strings.TrimSpace(localRef) == "" {
		return syncRefState{}, fmt.Errorf("git drs push requires an attached branch")
	}
	localRef = strings.TrimSpace(localRef)
	targetOID, err := gitOutput(ctx, "rev-parse", localRef)
	if err != nil {
		return syncRefState{}, err
	}

	remoteRef := strings.TrimPrefix(localRef, "refs/heads/")
	if upstream, upstreamErr := gitOutput(ctx, "rev-parse", "--symbolic-full-name", "@{upstream}"); upstreamErr == nil {
		prefix := "refs/remotes/" + remote + "/"
		if strings.HasPrefix(upstream, prefix) {
			remoteRef = strings.TrimPrefix(upstream, prefix)
		}
	}
	remoteRef = "refs/heads/" + strings.TrimPrefix(remoteRef, "refs/heads/")
	ackRef := storageAcknowledgmentRef(storage, remoteRef)

	_, ackOID, err := readRemoteSyncRefs(ctx, remote, remoteRef, ackRef)
	if err != nil {
		return syncRefState{}, err
	}
	if ackOID != "" {
		if _, err := gitOutput(ctx, "cat-file", "-e", ackOID+"^{commit}"); err != nil {
			if _, fetchErr := gitOutput(ctx, "fetch", "--no-tags", remote, ackRef); fetchErr != nil {
				return syncRefState{}, fmt.Errorf("fetch synchronization ref %s: %w", ackRef, fetchErr)
			}
		}
	}
	return syncRefState{
		LocalRef:  localRef,
		RemoteRef: remoteRef,
		TargetOID: targetOID,
		AckRef:    ackRef,
		AckOID:    ackOID,
	}, nil
}

func storageAcknowledgmentRef(storage *remoteruntime.GitContext, remoteRef string) string {
	endpoint := strings.TrimRight(strings.TrimSpace(storage.Endpoint), "/")
	if parsed, err := url.Parse(endpoint); err == nil {
		parsed.User = nil
		parsed.RawQuery = ""
		parsed.Fragment = ""
		endpoint = parsed.String()
	}
	scope := strings.Join([]string{
		endpoint,
		strings.TrimSpace(storage.Organization),
		strings.TrimSpace(storage.ProjectId),
		strings.TrimSpace(storage.BucketName),
		strings.Trim(strings.TrimSpace(storage.StoragePrefix), "/"),
	}, "\x00")
	// Old acknowledgments did not identify the destination. Bootstrap once in
	// the scoped namespace before using a ref as the next push baseline.
	return fmt.Sprintf("refs/git-drs/synced-v2/%x/%s", sha256.Sum256([]byte(scope)), strings.TrimPrefix(remoteRef, "refs/"))
}

func readRemoteSyncRefs(ctx context.Context, remote, remoteRef, ackRef string) (string, string, error) {
	out, err := gitOutput(ctx, "ls-remote", "--refs", remote, remoteRef, ackRef)
	if err != nil {
		return "", "", fmt.Errorf("read remote refs: %w", err)
	}
	return readRemoteSyncRefsOutput(out, remoteRef, ackRef)
}

func readRemoteSyncRefsOutput(out, remoteRef, ackRef string) (string, string, error) {
	var remoteOID, ackOID string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[1] {
		case remoteRef:
			remoteOID = fields[0]
		case ackRef:
			ackOID = fields[0]
		}
	}
	return remoteOID, ackOID, nil
}

func publishSyncRefs(ctx context.Context, remote string, state syncRefState, withHooks bool) error {
	lease := "--force-with-lease=" + state.AckRef + ":" + state.AckOID
	ackRefspec := state.TargetOID + ":" + state.AckRef
	if !withHooks {
		out, err := runCommand(ctx, "git", "push", "--no-verify", "--atomic", lease, remote, pushRefspec(state), ackRefspec)
		if err == nil {
			return nil
		}
		// A server that lacks atomic push rejects the entire request. Only
		// that capability error permits falling back to two separate pushes.
		if !strings.Contains(string(out), "the receiving end does not support --atomic push") {
			head, ack, readErr := readRemoteSyncRefs(ctx, remote, state.RemoteRef, state.AckRef)
			if readErr == nil && head == state.TargetOID && ack == state.TargetOID {
				return nil
			}
			return gitPublicationError(remote, "publish Git refs atomically", out, err)
		}
	}
	args := []string{"push"}
	if !withHooks {
		args = append(args, "--no-verify")
	}
	if out, err := runCommand(ctx, "git", append(args, remote, pushRefspec(state))...); err != nil {
		return gitPublicationError(remote, "push Git branch", out, err)
	}
	if out, err := runCommand(ctx, "git", "push", "--no-verify", lease, remote, ackRefspec); err != nil {
		return gitPublicationError(remote, "advance synchronization ref", out, err)
	}
	return nil
}

func gitPublicationError(remote, stage string, output []byte, err error) error {
	message := strings.TrimSpace(redactGitPushOutput(string(output)))
	if message == "" {
		message = err.Error()
	}
	return fmt.Errorf("git push failed at stage %q for remote %q: %s", stage, remote, message)
}
