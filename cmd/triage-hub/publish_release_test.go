package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/winoros/tidb-triage-hub/internal/store"
)

const testIndexTag = "data-latest"
const testReleaseEndpoint = "repos/example/triage/releases"

type fakePublication struct {
	githubRelease
	files map[string][]byte
	notes string
}

type fakeReleaseService struct {
	t                                   *testing.T
	byTag                               map[string]*fakePublication
	byResource                          map[string]*fakePublication
	nextID                              int64
	writes                              int
	failUpload, failIndex               bool
	extraAfterUpload, shadowAfterCreate bool
	beforeSwitch                        func()
	version, dir, lookupError           string
}

func (g *fakeReleaseService) add(tag string, draft bool) *fakePublication {
	g.nextID++
	r := &fakePublication{githubRelease: githubRelease{ID: g.nextID, Tag: tag, Draft: draft}, files: map[string][]byte{}}
	g.byTag[tag] = r
	g.byResource[fmt.Sprintf("%s/%d", testReleaseEndpoint, r.ID)] = r
	return r
}

func (g *fakeReleaseService) remove(r *fakePublication) {
	delete(g.byResource, fmt.Sprintf("%s/%d", testReleaseEndpoint, r.ID))
	if g.byTag[r.Tag] == r {
		delete(g.byTag, r.Tag)
	}
}

func (g *fakeReleaseService) run(_ context.Context, dir, name string, args ...string) (string, string, error) {
	t := g.t
	t.Helper()
	if name != "gh" {
		t.Fatalf("unexpected command %s", name)
	}
	reply := func(r *fakePublication) (string, string, error) {
		b, err := json.Marshal(r.githubRelease)
		return string(b), "", err
	}
	if len(args) < 6 || !slices.Equal(args[:4], []string{"api", "--hostname", "github.com", "--method"}) {
		t.Fatalf("unexpected command %v", args)
	}
	method, endpoint := args[4], args[5]
	if method == "GET" && endpoint == testReleaseEndpoint+"?per_page=100" {
		if !slices.Contains(args, "--paginate") {
			t.Fatal("release lookup must include later pages")
		}
		var out bytes.Buffer
		for _, r := range g.byResource {
			if err := json.NewEncoder(&out).Encode(r.githubRelease); err != nil {
				t.Fatal(err)
			}
		}
		if g.lookupError != "" {
			return out.String(), g.lookupError, errors.New("failed to fetch next page")
		}
		return out.String(), "", nil
	}
	if method != "GET" {
		g.writes++
	}
	value := func(prefix string) string {
		for _, s := range args[6:] {
			if strings.HasPrefix(s, prefix) {
				return strings.TrimPrefix(s, prefix)
			}
		}
		return ""
	}
	if resource, upload := strings.CutPrefix(endpoint, "https://uploads.github.com/"); upload {
		id, name, ok := strings.Cut(resource, "/assets?name=")
		r := g.byResource[id]
		if !ok || r == nil || !r.Draft || method != "POST" || !slices.Contains(args, "--input") || !slices.Contains(args, name) {
			t.Fatalf("unexpected upload %v", args)
		}
		if g.failUpload && len(r.files) == 1 {
			return "", "upload interrupted", errors.New("upload failed")
		}
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(args, fmt.Sprintf("Content-Length: %d", len(b))) {
			t.Fatal("incorrect upload length")
		}
		g.dir = dir
		r.files[name] = b
		r.Assets = append(r.Assets, releaseAsset{Name: name, State: "uploaded", Digest: fmt.Sprintf("sha256:%x", sha256.Sum256(b))})
		return "", "", nil
	}
	r := g.byResource[endpoint]
	if method == "GET" && r != nil {
		if g.extraAfterUpload {
			r.Assets = append(r.Assets, releaseAsset{Name: "debug.log"})
		}
		return reply(r)
	}
	if method == "POST" && endpoint == testReleaseEndpoint && slices.Contains(args, "draft=true") {
		tag := value("tag_name=")
		g.version = tag
		r = g.add(tag, true)
		if g.shadowAfterCreate {
			g.add(tag, true)
		}
		return reply(r)
	}
	if method == "PATCH" && r != nil && slices.Contains(args, "draft=false") {
		if !r.Draft || len(r.Assets) != 2 {
			t.Fatal("premature draft promotion")
		}
		r.Draft = false
		g.byTag[r.Tag] = r
		return reply(r)
	}
	if r != nil && r.Tag == testIndexTag && method == "PATCH" || endpoint == testReleaseEndpoint && value("tag_name=") == testIndexTag && method == "POST" {
		if g.beforeSwitch != nil {
			hook := g.beforeSwitch
			g.beforeSwitch = nil
			hook()
		}
		if g.failIndex {
			return "", "index update failed", errors.New("index failed")
		}
		if r == nil {
			r = g.add(testIndexTag, false)
		}
		if r.Draft {
			t.Fatal("modified existing rolling draft")
		}
		notesPath := value("body=@")
		if !filepath.IsAbs(notesPath) {
			t.Fatalf("invalid notes path %q", notesPath)
		}
		b, err := os.ReadFile(notesPath)
		if err != nil {
			t.Fatal(err)
		}
		r.notes = string(b)
		for tag, snapshot := range g.byTag {
			if strings.HasPrefix(tag, snapshotTagPrefix) && strings.Contains(r.notes, "Snapshot tag: "+tag+"\n") && !snapshot.Draft && len(snapshot.files) == 2 {
				return reply(r)
			}
		}
		t.Fatal("index did not point to a complete published snapshot")
	}
	t.Fatalf("unexpected request %v", args)
	return "", "", nil
}

func TestPublishDBReleaseProtocol(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "source.db")
	createTestPublishDB(t, db)
	t.Chdir(dir)
	if err := os.Mkdir("relative-temp", 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", "relative-temp")
	g := fakeReleaseService{t: t, byTag: map[string]*fakePublication{}, byResource: map[string]*fakePublication{}}
	publish := func(source string) (publishDBResult, error) {
		var out bytes.Buffer
		var res publishDBResult
		if err := executePublishDBWithDeps([]string{"--from-file", source, "--repo", "example/triage"}, &out, fixedPublishDeps(g.run)); err != nil {
			return res, err
		}
		err := json.Unmarshal(out.Bytes(), &res)
		return res, err
	}
	index := g.add(testIndexTag, false)
	index.notes = "previous"
	index.files[publishDBName] = []byte("legacy")
	g.failUpload = true
	if _, err := publish(db); err == nil || index.notes != "previous" || len(g.byTag[g.version].files) != 1 || !g.byTag[g.version].Draft {
		t.Fatalf("partial upload: %v", err)
	}
	expectedDB := filepath.Join(dir, "expected-public.db")
	if err := store.ExportPublicBackup(context.Background(), db, expectedDB); err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile(expectedDB)
	if err != nil {
		t.Fatal(err)
	}
	// Model the first release with the same database bytes and the old two-line manifest.
	gzBytes := g.byTag[g.version].files[publishGzipName]
	oldManifest := fmt.Sprintf("%x  %s\n%x  %s\n", sha256.Sum256(expected), publishDBName, sha256.Sum256(gzBytes), publishGzipName)
	oldTag := fmt.Sprintf("%s%x", snapshotTagPrefix, sha256.Sum256([]byte(oldManifest)))
	if oldTag == g.version {
		t.Fatal("new format reused the first release tag")
	}
	old := g.add(oldTag, false)
	old.notes = "Snapshot tag: " + oldTag
	old.files = map[string][]byte{publishDBName: expected, publishGzipName: gzBytes, publishManifestName: []byte(oldManifest)}
	checkRefusal := func(why string) {
		t.Helper()
		before := g.writes
		if _, err := publish(db); err == nil || !strings.Contains(err.Error(), why) || g.writes != before {
			t.Fatalf("expected %s refusal without writes, got %v (%d writes)", why, err, g.writes-before)
		}
	}
	g.failUpload = false
	checkRefusal("draft")
	g.remove(g.byTag[g.version]) // An operator has removed the incomplete draft.
	g.extraAfterUpload = true
	if _, err := publish(db); err == nil || index.notes != "previous" || !g.byTag[g.version].Draft {
		t.Fatalf("draft with unexpected asset: %v", err)
	}
	g.extraAfterUpload = false
	g.remove(g.byTag[g.version])
	g.failIndex = true
	g.shadowAfterCreate = true // Tag lookup would now resolve another publisher's draft.
	if _, err := publish(db); err == nil || index.notes != "previous" || g.byTag[g.version].Draft {
		t.Fatalf("index failure: %v", err)
	}
	g.failIndex = false
	g.shadowAfterCreate = false
	for _, r := range g.byResource {
		if r.Draft && r.ID > g.byTag[g.version].ID {
			if len(r.files) != 0 {
				t.Fatal("competing draft received uploads")
			}
			checkRefusal("draft")
			g.remove(r)
		}
	}
	version := g.byTag[g.version]
	assets := slices.Clone(version.Assets)
	version.Assets = append(version.Assets, releaseAsset{Name: "audit.log"})
	checkRefusal("assets")
	version.Assets = slices.Clone(assets)
	version.Assets[0].Digest = "incorrect"
	checkRefusal("digest")
	version.Assets = slices.Clone(assets)
	version.Assets[1] = version.Assets[0]
	checkRefusal("asset")
	version.Assets = assets
	index.Draft = true
	checkRefusal("draft")
	index.Draft = false
	if res, err := publish(db); err != nil || res.Action != "updated" || res.ReleaseURL != "https://github.com/example/triage/releases/tag/data-latest" || string(index.files[publishDBName]) != "legacy" {
		t.Fatalf("retry with existing public version: %+v %v", res, err)
	}
	files := version.files
	z, err := gzip.NewReader(bytes.NewReader(files[publishGzipName]))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, expected) {
		t.Fatal("gzip disagrees with database")
	}
	sums := fmt.Sprintf("%x  %s\n", sha256.Sum256(files[publishGzipName]), publishGzipName)
	if string(files[publishManifestName]) != sums {
		t.Fatal("checksum mismatch")
	}
	if version.Tag != fmt.Sprintf("%s%x", snapshotTagPrefix, sha256.Sum256([]byte(sums))) {
		t.Fatal("snapshot tag does not identify the new manifest")
	}
	if g.byTag[oldTag] != old || old.notes != "Snapshot tag: "+oldTag || len(old.files) != 3 || !bytes.Equal(old.files[publishDBName], expected) || !bytes.Equal(old.files[publishGzipName], gzBytes) || string(old.files[publishManifestName]) != oldManifest {
		t.Fatal("previous three-asset release changed")
	}
	link := "https://github.com/example/triage/releases/download/" + version.Tag + "/"
	if strings.Contains(index.notes, link+publishDBName+")") || !strings.Contains(index.notes, link+publishGzipName+")") || !strings.Contains(index.notes, link+publishManifestName+")") {
		t.Fatal("rolling index must link to exactly the two published assets")
	}
	if _, err := os.Stat(g.dir); !os.IsNotExist(err) {
		t.Fatal("temporary staging directory remains")
	}
	g.remove(index)
	if res, err := publish(db); err != nil || res.Action != "created" {
		t.Fatalf("create index: %+v %v", res, err)
	}

	// Pause publisher A immediately before its pointer update. B publishes
	// different bytes and updates the index; both versions must stay usable.
	otherDB := filepath.Join(dir, "other.db")
	if err := copyFileContents(db, otherDB, 0600); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite", otherDB)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec("UPDATE issue_relations SET reason='another snapshot'")
	if closeErr := conn.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	var other *fakePublication
	g.beforeSwitch = func() {
		if _, err := publish(otherDB); err != nil {
			t.Fatal(err)
		}
		other = g.byTag[g.version]
		if other == version || !strings.Contains(g.byTag[testIndexTag].notes, other.Tag) {
			t.Fatal("interleaved publisher failed to switch index")
		}
	}
	if _, err := publish(db); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(g.byTag[testIndexTag].notes, version.Tag) || other == nil || other.Draft || bytes.Equal(other.files[publishGzipName], files[publishGzipName]) {
		t.Fatal("interleaved publishers mixed versions")
	}
	for _, msg := range []string{"HTTP 403: rate limit", "release not found"} {
		g.lookupError = msg
		checkRefusal(msg)
	}
}
