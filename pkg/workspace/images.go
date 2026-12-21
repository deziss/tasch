package workspace

import (
	"fmt"
	"regexp"
	"strings"
)

// validDockerImage matches standard Docker image references (registry/repo:tag or @digest)
// without shell metacharacters or whitespace.
var validDockerImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._\-/:@]*$`)

// ImageCatalog manages allowed workspace Docker images and resolves aliases.
type ImageCatalog struct {
	defaultImage      string
	allowCustomImages bool
	byName            map[string]ImageSpec
	ordered           []ImageSpec
}

// DefaultImages returns a built-in catalog used when no custom images are configured.
func DefaultImages() []ImageSpec {
	return []ImageSpec{
		{
			Name:            "base",
			DockerImage:     "ubuntu:24.04",
			Description:     "Minimal Ubuntu 24.04 workspace",
			DefaultCPUs:     2,
			DefaultMemoryMB: 4096,
			SupportsJupyter: true,
			SupportsVSCode:  true,
		},
		{
			Name:            "pytorch",
			DockerImage:     "nvcr.io/nvidia/pytorch:24.09-py3",
			Description:     "PyTorch GPU workspace with CUDA and JupyterLab",
			DefaultGPUs:     1,
			DefaultCPUs:     4,
			DefaultMemoryMB: 16384,
			SupportsJupyter: true,
			SupportsVSCode:  true,
		},
		{
			Name:            "jupyter-scipy",
			DockerImage:     "quay.io/jupyter/scipy-notebook:latest",
			Description:     "JupyterLab data science & SciPy environment",
			DefaultCPUs:     2,
			DefaultMemoryMB: 8192,
			SupportsJupyter: true,
			SupportsVSCode:  false,
		},
	}
}

// NewImageCatalog builds an ImageCatalog from configured images and policy.
func NewImageCatalog(images []ImageSpec, defaultImage string, allowCustom bool) *ImageCatalog {
	if len(images) == 0 {
		images = DefaultImages()
	}
	byName := make(map[string]ImageSpec, len(images))
	ordered := make([]ImageSpec, 0, len(images))
	for _, img := range images {
		if img.Name == "" || img.DockerImage == "" {
			continue
		}
		byName[img.Name] = img
		ordered = append(ordered, img)
	}
	if defaultImage == "" && len(ordered) > 0 {
		defaultImage = ordered[0].Name
	}
	return &ImageCatalog{
		defaultImage:      defaultImage,
		allowCustomImages: allowCustom,
		byName:            byName,
		ordered:           ordered,
	}
}

// List returns all cataloged workspace images in configured order.
func (c *ImageCatalog) List() []ImageSpec {
	out := make([]ImageSpec, len(c.ordered))
	copy(out, c.ordered)
	return out
}

// Resolve selects an ImageSpec by alias or Docker image reference.
// Empty input selects the catalog's default image.
func (c *ImageCatalog) Resolve(requested string) (ImageSpec, error) {
	ref := strings.TrimSpace(requested)
	if ref == "" {
		ref = c.defaultImage
	}
	if ref == "" {
		return ImageSpec{}, fmt.Errorf("no workspace image specified and no default image configured")
	}

	if spec, ok := c.byName[ref]; ok {
		return spec, nil
	}
	for _, spec := range c.ordered {
		if spec.DockerImage == ref {
			return spec, nil
		}
	}

	if !c.allowCustomImages {
		return ImageSpec{}, fmt.Errorf("image %q is not in the allowed workspace catalog (custom images disabled)", ref)
	}
	if !ValidateImageRef(ref) {
		return ImageSpec{}, fmt.Errorf("invalid docker image reference %q", ref)
	}

	return ImageSpec{
		Name:            ref,
		DockerImage:     ref,
		Description:     "Custom Docker image",
		SupportsJupyter: true,
		SupportsVSCode:  true,
	}, nil
}

// ValidateImageRef checks that a Docker image string contains only safe reference characters.
func ValidateImageRef(ref string) bool {
	if ref == "" || len(ref) > 256 {
		return false
	}
	if strings.Contains(ref, "..") {
		return false
	}
	return validDockerImage.MatchString(ref)
}
