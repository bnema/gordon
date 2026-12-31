package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/bnema/gordon/internal/adapters/in/cli/remote"
	"github.com/bnema/gordon/internal/domain"
)

type remoteInferenceProbe func(context.Context, *remote.Client) (bool, error)

func inferPushRemote(ctx context.Context, imageArg, _, dockerfile string) (*remote.ResolvedRemote, error) {
	if imageArg == "" {
		detected, err := detectImageName(dockerfile)
		if err != nil {
			return nil, err
		}
		imageArg = detected
	}
	classified := classifyPushArgument(imageArg)
	return inferRemoteForImage(ctx, classified.repository)
}

func inferRemoteForImage(ctx context.Context, imageName string) (*remote.ResolvedRemote, error) {
	return inferSavedRemote(ctx, "image", imageName, func(ctx context.Context, client *remote.Client) (bool, error) {
		tags, err := client.ListTags(ctx, imageName)
		if err != nil {
			if isRemoteNotFoundError(err) {
				return false, nil
			}
			return false, err
		}
		return len(tags) > 0, nil
	})
}

func inferRemoteForRepository(ctx context.Context, repository string) (*remote.ResolvedRemote, error) {
	return inferSavedRemote(ctx, "repository", repository, func(ctx context.Context, client *remote.Client) (bool, error) {
		tags, err := client.ListTags(ctx, repository)
		if err != nil {
			if isRemoteNotFoundError(err) {
				return false, nil
			}
			return false, err
		}
		return len(tags) > 0, nil
	})
}

func inferSavedRemote(ctx context.Context, targetKind, target string, probe remoteInferenceProbe) (*remote.ResolvedRemote, error) {
	remotes, ok := loadInferenceCandidateRemotes()
	if !ok {
		return nil, nil
	}

	// A token given for this invocation belongs to one server. Probing would
	// hand it to every candidate, and a candidate can claim any repository.
	if len(remotes) > 1 && invocationToken() != "" {
		return nil, fmt.Errorf("--token-file or GORDON_TOKEN is set but %d saved remotes could receive it; select one with --remote", len(remotes))
	}

	names := sortedRemoteNames(remotes)
	matches := make([]*remote.ResolvedRemote, 0, len(names))
	probeFailures := make([]string, 0)

	for _, name := range names {
		entry := remotes[name]
		matched, err := probe(ctx, newInferenceTargetClient(name, entry))
		if err != nil {
			probeFailures = append(probeFailures, fmt.Sprintf("%s (%v)", name, err))
			continue
		}
		if matched {
			matches = append(matches, resolvedRemoteFromEntry(name, entry))
		}
	}

	if len(probeFailures) > 0 {
		return nil, fmt.Errorf("could not safely infer remote for %s %q because probing failed for: %s; use --remote", targetKind, target, strings.Join(probeFailures, ", "))
	}

	if len(matches) > 1 {
		names := make([]string, 0, len(matches))
		for _, match := range matches {
			names = append(names, match.DisplayName())
		}
		return nil, fmt.Errorf("multiple saved remotes match %s %q: %s; use --remote", targetKind, target, strings.Join(names, ", "))
	}

	if len(matches) == 1 {
		return matches[0], nil
	}

	return nil, nil
}

func loadInferenceCandidateRemotes() (map[string]remote.RemoteEntry, bool) {
	if _, ok := resolveExplicitTargetName(); ok {
		return nil, false
	}

	remotes, err := remote.LoadRemotes("")
	if err != nil || remotes == nil {
		return nil, false
	}
	if remotes.Active != "" {
		return nil, false
	}
	if len(remotes.Remotes) == 0 {
		return nil, false
	}

	return remotes.Remotes, true
}

func resolvedRemoteFromEntry(name string, entry remote.RemoteEntry) *remote.ResolvedRemote {
	return &remote.ResolvedRemote{
		Name:        name,
		URL:         entry.URL,
		Token:       resolveTokenForTarget(name, entry),
		InsecureTLS: resolveInsecureForTarget(name, entry),
	}
}

func isRemoteNotFoundError(err error) bool {
	if httpErr, ok := errors.AsType[*remote.HTTPError](err); ok {
		return httpErr.StatusCode == http.StatusNotFound
	}
	return errors.Is(err, domain.ErrRouteNotFound)
}

func resolveExplicitTargetName() (string, bool) {
	if target := strings.TrimSpace(remoteFlag); target != "" {
		return target, true
	}
	if target := strings.TrimSpace(os.Getenv("GORDON_REMOTE")); target != "" {
		return target, true
	}
	return "", false
}

// invocationToken returns the token given for this invocation, if any.
func invocationToken() string {
	if token := strings.TrimSpace(tokenFlag); token != "" {
		return token
	}
	return strings.TrimSpace(os.Getenv("GORDON_TOKEN"))
}

func resolveTokenForTarget(name string, entry remote.RemoteEntry) string {
	if token := invocationToken(); token != "" {
		return token
	}
	if name != "" {
		return remote.ResolveTokenForRemote(name, entry)
	}
	return ""
}

func resolveInsecureForTarget(name string, entry remote.RemoteEntry) bool {
	if insecureTLSFlag {
		return true
	}
	if env := strings.TrimSpace(os.Getenv("GORDON_INSECURE")); env != "" {
		if value, err := strconv.ParseBool(env); err == nil {
			return value
		}
	}
	if name != "" {
		return entry.InsecureTLS
	}
	return false
}

func newInferenceTargetClient(name string, entry remote.RemoteEntry) *remote.Client {
	return remote.NewClient(entry.URL, remoteClientOptions(resolveTokenForTarget(name, entry), resolveInsecureForTarget(name, entry))...)
}
