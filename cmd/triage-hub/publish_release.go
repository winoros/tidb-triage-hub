package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type githubRelease struct {
	ID     int64          `json:"id"`
	Tag    string         `json:"tag_name"`
	Draft  bool           `json:"draft"`
	Assets []releaseAsset `json:"assets"`
}

type releaseAsset struct {
	Name   string `json:"name"`
	State  string `json:"state"`
	Digest string `json:"digest"`
}

type releasePublisher struct {
	run       publishCmdRunner
	dir, repo string
}

// The authenticated releases list includes drafts for publishers. Read every page
// before making any changes, including when a published tag also has a draft.
func (p releasePublisher) publishedTargets(ctx context.Context, rolling, version string) (map[string]*githubRelease, error) {
	out, err := p.api(ctx, "list releases", "GET", "repos/"+p.repo+"/releases?per_page=100",
		"--paginate", "--jq", ".[] | {id,tag_name,draft}")
	if err != nil {
		return nil, err
	}
	found := make(map[string]*githubRelease)
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var r githubRelease
		if err := dec.Decode(&r); err == io.EOF {
			return found, nil
		} else if err != nil {
			return nil, fmt.Errorf("read releases: %w", err)
		}
		if r.Tag != rolling && r.Tag != version {
			continue
		}
		if r.Draft {
			return nil, existingDraftError(r.Tag)
		}
		if r.ID <= 0 {
			return nil, fmt.Errorf("invalid release ID for %s", r.Tag)
		}
		found[r.Tag] = &r
	}
}

func decodeRelease(output, tag string) (*githubRelease, error) {
	var r githubRelease
	if err := json.Unmarshal([]byte(output), &r); err != nil {
		return nil, fmt.Errorf("read release %s: %w", tag, err)
	}
	if r.ID <= 0 || r.Tag != tag {
		return nil, fmt.Errorf("unexpected release identity for %s (id %d, tag %q)", tag, r.ID, r.Tag)
	}
	return &r, nil
}

func (p releasePublisher) api(ctx context.Context, operation, method, endpoint string, flags ...string) (string, error) {
	args := append([]string{"api", "--hostname", "github.com", "--method", method, endpoint}, flags...)
	output, stderr, err := p.run(ctx, p.dir, "gh", args...)
	if err != nil {
		return "", formatGHCommandError(operation, err, stderr)
	}
	return output, nil
}

func verifySnapshotAssets(assets []releaseAsset, expected []publishAssetSummary) error {
	if len(assets) != len(expected) {
		return fmt.Errorf("expected %d assets, found %d", len(expected), len(assets))
	}
	want := make(map[string]string, len(expected))
	for _, f := range expected {
		want[f.Name] = "sha256:" + f.SHA256
	}
	for _, a := range assets {
		digest, ok := want[a.Name]
		if !ok || a.State != "uploaded" || a.Digest != digest {
			return fmt.Errorf("unexpected asset %q, state %q or digest %q", a.Name, a.State, a.Digest)
		}
		delete(want, a.Name)
	}
	return nil
}

func existingDraftError(tag string) error {
	return fmt.Errorf("release %s already has a draft; inspect and resolve it manually before retrying", tag)
}

func (p releasePublisher) snapshot(ctx context.Context, bundle stagedPublishBundle, current *githubRelease) error {
	tag := bundle.VersionTag
	files := append(append([]publishAssetSummary(nil), bundle.Assets...), bundle.Manifest)
	if current != nil {
		if err := p.verify(ctx, current, files); err != nil {
			return fmt.Errorf("verify published snapshot %s: %w", tag, err)
		}
		return nil
	}

	endpoint := "repos/" + p.repo + "/releases"
	out, err := p.api(ctx, "create snapshot draft "+tag, "POST", endpoint, "-f", "tag_name="+tag, "-f", "name="+tag, "-F", "body=@"+bundle.NotesPath, "-F", "draft=true", "-f", "make_latest=false")
	if err != nil {
		return err
	}
	draft, err := decodeRelease(out, tag)
	if err != nil {
		return err
	}
	if !draft.Draft {
		return fmt.Errorf("expected new snapshot %s to be a draft", tag)
	}

	// Bind every operation to the ID returned by creation. A concurrent
	// same-tag draft belongs to its creator, even if tag lookup finds it.
	resource := fmt.Sprintf("%s/%d", endpoint, draft.ID)
	for _, f := range files {
		upload := "https://uploads.github.com/" + resource + "/assets?name=" + f.Name
		if _, err := p.api(ctx, "upload "+f.Name+" to "+tag, "POST", upload, "--input", f.Name, "-H", "Content-Type: application/octet-stream", "-H", fmt.Sprintf("Content-Length: %d", f.SizeBytes)); err != nil {
			return err
		}
	}
	if err := p.verify(ctx, draft, files); err != nil {
		return fmt.Errorf("verify uploaded snapshot %s: %w", tag, err)
	}
	_, err = p.api(ctx, "publish verified snapshot "+tag, "PATCH", resource, "-F", "draft=false", "-f", "make_latest=false")
	return err
}

// Read digests from GitHub REST for both new and previously published releases.
func (p releasePublisher) verify(ctx context.Context, release *githubRelease, files []publishAssetSummary) error {
	resource := fmt.Sprintf("repos/%s/releases/%d", p.repo, release.ID)
	out, err := p.api(ctx, "inspect snapshot "+release.Tag, "GET", resource)
	if err != nil {
		return err
	}
	current, err := decodeRelease(out, release.Tag)
	if err != nil {
		return err
	}
	if current.Draft != release.Draft || current.ID != release.ID {
		return fmt.Errorf("snapshot %s changed during publication", release.Tag)
	}
	return verifySnapshotAssets(current.Assets, files)
}

func publishGitHubRelease(ctx context.Context, run publishCmdRunner, dir, repo, tag, title string, bundle stagedPublishBundle) (string, string, error) {
	p := releasePublisher{run: run, dir: dir, repo: repo}
	targets, err := p.publishedTargets(ctx, tag, bundle.VersionTag)
	if err != nil {
		return "", "", err
	}
	if err := p.snapshot(ctx, bundle, targets[bundle.VersionTag]); err != nil {
		return "", "", err
	}
	// A single metadata update selects one verified version. Keep legacy
	// assets available to readers still using the previous download URLs.
	endpoint := "repos/" + repo + "/releases"
	args := []string{"-f", "name=" + title, "-F", "body=@" + bundle.NotesPath, "-f", "make_latest=false"}
	method, action := "POST", "created"
	if current := targets[tag]; current != nil {
		method, action = "PATCH", "updated"
		endpoint = fmt.Sprintf("%s/%d", endpoint, current.ID)
	} else {
		args = append(args, "-f", "tag_name="+tag)
	}
	if _, err := p.api(ctx, "switch rolling release "+tag, method, endpoint, args...); err != nil {
		return "", "", err
	}
	return action, "https://github.com/" + repo + "/releases/tag/" + escapeURLPathSegments(tag), nil
}
