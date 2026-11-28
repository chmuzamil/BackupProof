package source

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/chmuzamil/backupproof/internal/engine"
)

// What a Docker app needs on a new server besides its data: the Compose
// project folder (compose files, .env and env_file files, secret files,
// Dockerfiles and build contexts), and the images that were built here
// rather than pulled, which nothing else can download again.

// ProjectPrefix and ImagePrefix are where these go in a backup.
const (
	ProjectPrefix = "docker/project"
	ImagePrefix   = "docker/images/"
)

// skipInProject are folders in a project that are rebuilt, not configured.
var skipInProject = map[string]bool{".git": true, "node_modules": true}

func addProjectFolders(ctx context.Context, cs []dockerContainer, b *engine.Builder, log engine.Logger) []string {
	var dirs, binds []string
	for _, c := range cs {
		if wd := c.Labels["com.docker.compose.project.working_dir"]; wd != "" {
			dirs = append(dirs, path.Clean(wd))
		}
		for _, m := range c.Mounts {
			if m.Type == "bind" {
				binds = append(binds, path.Clean(m.Source))
			}
		}
	}
	var done []string
	for _, wd := range uniq(dirs) {
		if !strings.HasPrefix(wd, "/") || wd == "/" || b.Denied(wd) {
			continue
		}
		if fi, err := os.Stat(wd); err != nil || !fi.IsDir() {
			b.Warn("the Docker app's project folder %s isn't there, so its Compose files aren't in this backup", wd)
			continue
		}
		// Data mounted into the containers is the app's data, not its setup:
		// that is what the mounted-folders option is for.
		skip := func(p string) bool {
			if skipInProject[filepath.Base(p)] {
				return true
			}
			sp := filepath.ToSlash(p)
			for _, m := range binds {
				if m != wd && sp == m {
					return true
				}
			}
			return false
		}
		log("backing up the app's project folder %s", wd)
		if err := b.AddTreeSkipping(ctx, wd, ProjectPrefix+wd, skip); err != nil {
			b.Warn("the Docker app's project folder %s couldn't be backed up: %v", wd, err)
			continue
		}
		done = append(done, wd)
	}
	return done
}

// addLocalImages saves each image the containers run that has no registry
// digest: built here, so a new server can't pull it.
func addLocalImages(ctx context.Context, cs []dockerContainer, b *engine.Builder, log engine.Logger) []string {
	var refs []string
	for _, c := range cs {
		refs = append(refs, c.Image)
	}
	var done []string
	for _, ref := range uniq(refs) {
		out, err := docker(ctx, "image", "inspect", "--format", "{{len .RepoDigests}}", ref)
		if err != nil || strings.TrimSpace(string(out)) != "0" {
			continue
		}
		log("saving image %s, which was built on this server", ref)
		if _, err := streamCommand(ctx, b, ImagePrefix+imageFileName(ref), exec.CommandContext(ctx, "docker", "save", ref)); err != nil {
			b.Warn("the image %s was built on this server and couldn't be saved (%v), so a new server would have to build it again", ref, err)
			continue
		}
		done = append(done, ref)
	}
	return done
}

// imageFileName is a file name for an image reference: "app-web:latest" →
// "app-web_latest.tar".
func imageFileName(ref string) string {
	return safeFileName(strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(ref)) + ".tar"
}

// LoadImage loads an image saved with docker save.
func LoadImage(ctx context.Context, file string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.CommandContext(ctx, "docker", "load")
	if err := runWithInput(cmd, f); err != nil {
		return fmt.Errorf("loading image %s: %w", filepath.Base(file), err)
	}
	return nil
}
