package tartoci

import (
	"path"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
)

// IsRemoteRef reports whether arg looks like a remote OCI image reference
// (e.g. "ghcr.io/cirruslabs/macos-sequoia-base:latest") rather than a local
// Tart VM name (e.g. "macos-ventura").
func IsRemoteRef(arg string) bool {
	return strings.ContainsAny(arg, "/:@")
}

// DefaultVMName derives a filesystem-safe Lume VM name from an OCI image
// reference when the caller does not provide an explicit target name.
//
// Examples:
//   - ghcr.io/cirruslabs/macos-sequoia-base:latest -> macos-sequoia-base
//   - ghcr.io/cirruslabs/ubuntu:24.04              -> ubuntu-24.04
//   - ghcr.io/cirruslabs/ubuntu@sha256:deadbeef... -> ubuntu
func DefaultVMName(imageRef string) string {
	ref, err := name.ParseReference(imageRef)
	if err != nil {
		return sanitizeVMName(path.Base(imageRef))
	}

	base := path.Base(ref.Context().RepositoryStr())
	switch r := ref.(type) {
	case name.Tag:
		tag := r.TagStr()
		if tag != "" && tag != "latest" {
			return sanitizeVMName(base + "-" + tag)
		}
	}
	return sanitizeVMName(base)
}

func sanitizeVMName(s string) string {
	replacer := strings.NewReplacer("/", "-", ":", "-", "@", "-")
	clean := strings.Trim(replacer.Replace(s), "-. ")
	if clean == "" {
		return "tart-vm"
	}
	return clean
}
