// Command publish-images pushes the tested per-architecture images to the
// release repository and assembles their multi-platform tags. Every archive is
// validated before the first registry write, and manifests are pushed by digest
// so no intermediate tag ever appears on the package.
//
// With -check it validates one architecture's archive and writes nothing, so
// the job that saves an image learns at once whether a release could publish it.
package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/google/go-containerregistry/pkg/v1/validate"
)

var architectures = []string{"amd64", "arm64"}

// ociLabels are required on every published image.
var ociLabels = []string{"created", "title", "description", "licenses", "url", "source", "revision", "version"}

func main() {
	check := flag.String("check", "", "validate the archive saved for this architecture without publishing")
	flag.Parse()
	artifacts := os.Getenv("UPGRADE_IMAGES")
	if artifacts == "" {
		artifacts = "/tmp/upgrade-images"
	}
	if *check != "" {
		if !slices.Contains(architectures, *check) {
			fmt.Fprintf(os.Stderr, "unknown architecture %q\n", *check)
			os.Exit(1)
		}
		if _, err := loadTested(artifacts, *check, os.Getenv("GITHUB_SHA")); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	var tags []string
	for _, tag := range strings.Split(os.Getenv("RELEASE_TAGS"), "\n") {
		if tag = strings.TrimSpace(tag); tag != "" {
			tags = append(tags, tag)
		}
	}
	index, err := publish(context.Background(), artifacts, strings.ToLower(os.Getenv("RELEASE_IMAGE")), os.Getenv("GITHUB_SHA"), tags, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(index)
}

// publish validates every archive, then pushes each image by digest and tags a
// manifest list referencing them. It returns the published index reference.
func publish(ctx context.Context, artifacts, image, revision string, tags []string, opts ...remote.Option) (string, error) {
	if !regexp.MustCompile(`^[a-z0-9.:/_-]+$`).MatchString(image) || !regexp.MustCompile(`^[a-f0-9]{40}$`).MatchString(revision) {
		return "", errors.New("invalid image repository or release revision")
	}
	if len(tags) == 0 {
		return "", errors.New("release tags must be nonempty and unique")
	}
	seen := map[string]bool{}
	tag := regexp.MustCompile(`^` + regexp.QuoteMeta(image) + `:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	for _, t := range tags {
		if seen[t] {
			return "", errors.New("release tags must be nonempty and unique")
		}
		if !tag.MatchString(t) {
			return "", fmt.Errorf("release tag does not belong to %s: %s", image, t)
		}
		seen[t] = true
	}
	repository, err := name.NewRepository(image)
	if err != nil {
		return "", err
	}
	var images []v1.Image
	var addenda []mutate.IndexAddendum
	for _, arch := range architectures {
		img, err := loadTested(artifacts, arch, revision)
		if err != nil {
			return "", err
		}
		images = append(images, img)
		addenda = append(addenda, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}}})
	}
	opts = append(opts, remote.WithContext(ctx))
	for _, img := range images {
		digest, err := img.Digest()
		if err != nil {
			return "", err
		}
		if err := remote.Write(repository.Digest(digest.String()), img, opts...); err != nil {
			return "", err
		}
	}
	index := mutate.IndexMediaType(mutate.AppendManifests(empty.Index, addenda...), types.DockerManifestList)
	for i, t := range tags {
		ref, err := name.NewTag(t)
		if err != nil {
			return "", err
		}
		if i == 0 {
			err = remote.WriteIndex(ref, index, opts...)
		} else {
			err = remote.Tag(ref, index, opts...)
		}
		if err != nil {
			return "", err
		}
	}
	digest, err := index.Digest()
	if err != nil {
		return "", err
	}
	return image + "@" + digest.String(), nil
}

// loadTested returns the image the upgrade job saved for arch under artifacts.
func loadTested(artifacts, arch, revision string) (v1.Image, error) {
	expected, err := os.ReadFile(filepath.Join(artifacts, arch+".id"))
	if err != nil {
		return nil, err
	}
	return inspectArchive(filepath.Join(artifacts, arch+".tar"), strings.TrimSpace(string(expected)), arch, revision)
}

// inspectArchive loads the tested image for arch and rejects anything but the
// image the upgrade job saved.
func inspectArchive(path, expectedID, arch, revision string) (v1.Image, error) {
	img, err := tarball.ImageFromPath(path, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: expected exactly the tested %s image: %w", path, arch, err)
	}
	id, err := img.ConfigName()
	if err != nil {
		return nil, err
	}
	if id.String() != expectedID {
		// Docker's containerd image store names an image by its manifest
		// digest, where the classic store named it by its config digest.
		config, err := manifestConfig(path, expectedID)
		if err != nil || config != id {
			return nil, fmt.Errorf("%s: image ID differs from the tested image", path)
		}
	}
	config, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	if config.OS != "linux" || config.Architecture != arch {
		return nil, fmt.Errorf("%s: unexpected image platform %s/%s", path, config.OS, config.Architecture)
	}
	labels := config.Config.Labels
	if labels["org.opencontainers.image.revision"] != revision {
		return nil, fmt.Errorf("%s: source revision differs from the release commit", path)
	}
	for _, label := range ociLabels {
		if _, ok := labels["org.opencontainers.image."+label]; !ok {
			return nil, fmt.Errorf("%s: missing OCI label %s", path, label)
		}
	}
	if err := validate.Image(img); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return img, nil
}

// maxManifestBytes is the largest image manifest registries accept.
const maxManifestBytes = 4 << 20

// manifestConfig returns the config digest of the image manifest the archive
// stores under digest. It fails when the archive holds no such manifest or
// the stored bytes do not hash to digest.
func manifestConfig(path, digest string) (v1.Hash, error) {
	want, err := v1.NewHash(digest)
	if err != nil {
		return v1.Hash{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return v1.Hash{}, err
	}
	defer file.Close()
	blob := "blobs/" + want.Algorithm + "/" + want.Hex
	reader := tar.NewReader(file)
	for {
		header, err := reader.Next()
		if err != nil {
			return v1.Hash{}, err
		}
		if filepath.ToSlash(filepath.Clean(header.Name)) != blob {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(reader, maxManifestBytes+1))
		if err != nil {
			return v1.Hash{}, err
		}
		if len(data) > maxManifestBytes {
			return v1.Hash{}, errors.New("manifest is too large")
		}
		if got, _, err := v1.SHA256(bytes.NewReader(data)); err != nil || got != want {
			return v1.Hash{}, errors.New("manifest does not match its digest")
		}
		manifest, err := v1.ParseManifest(bytes.NewReader(data))
		if err != nil {
			return v1.Hash{}, err
		}
		return manifest.Config.Digest, nil
	}
}
