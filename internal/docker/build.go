// Package docker provides helpers for building Docker images and pushing them to ECR.
package docker

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// containerCLI returns "docker" if reachable, falling back to "podman".
func containerCLI(ctx context.Context) string {
	if _, err := exec.LookPath("docker"); err == nil {
		if exec.CommandContext(ctx, "docker", "info", "--format", "{{.ID}}").Run() == nil {
			return "docker"
		}
	}
	if path, err := exec.LookPath("podman"); err == nil {
		return path
	}
	return "docker"
}

// ECRClient is the subset of ECR operations needed by this package.
// *internalaws.ECRClient satisfies this interface.
type ECRClient interface {
	ImageExists(ctx context.Context, repoName, tag string) (bool, error)
	CreateRepository(ctx context.Context, name string) (string, error)
	AuthToken(ctx context.Context) (string, error)
}

// BuildOptions configures a Docker build+push operation.
type BuildOptions struct {
	Dockerfile     string // Dockerfile content as a string (mutually exclusive with BuildContext)
	BuildContext   string // path to a directory containing Dockerfile and build files
	DockerfilePath string // explicit Dockerfile path within BuildContext (optional; for non-standard names)
	Lang           string // "python", "go", "julia", "typescript", "r"
	EnvHash        string // SHA256 hex string — used as the ECR image tag
	ECRBaseURI     string // e.g. "123456789012.dkr.ecr.us-east-1.amazonaws.com"
	Region         string
	BuildArgs      map[string]string // optional --build-arg values
	// Arch is the CPU architecture to build for, "amd64" (the default when
	// empty) or "arm64". It is passed as --platform linux/{Arch}, so the
	// image runs on ECS tasks of that architecture whatever the host is.
	Arch string
}

// Platform returns the platform the image is built for: "linux/{Arch}",
// with Arch defaulting to amd64.
func (o BuildOptions) Platform() string {
	if o.Arch == "" {
		return "linux/amd64"
	}
	return "linux/" + o.Arch
}

// ImageURI returns the full ECR image URI for these options.
func (o BuildOptions) ImageURI() string {
	return fmt.Sprintf("%s/burst-workers-%s:%s", o.ECRBaseURI, o.Lang, o.EnvHash)
}

// RepoName returns the ECR repository name for these options.
func (o BuildOptions) RepoName() string {
	return "burst-workers-" + o.Lang
}

// BuildAndPush builds a Docker image from opts.Dockerfile and pushes it to ECR.
// Returns the full image URI immediately if ECR already has the image tagged with
// opts.EnvHash (idempotent). Progress output is streamed to w with "[docker] " and
// "[ecr] " prefixes.
func BuildAndPush(ctx context.Context, ecrc ECRClient, opts BuildOptions, w io.Writer) (string, error) {
	uri := opts.ImageURI()
	repoName := opts.RepoName()

	// Skip build if image already exists in ECR.
	exists, err := ecrc.ImageExists(ctx, repoName, opts.EnvHash)
	if err != nil {
		return "", fmt.Errorf("checking ECR for existing image: %w", err)
	}
	if exists {
		return uri, nil
	}

	// Ensure ECR repository exists.
	if _, err := ecrc.CreateRepository(ctx, repoName); err != nil {
		return "", fmt.Errorf("creating ECR repository: %w", err)
	}

	// Resolve build context directory.
	var buildDir string
	var cleanup func()
	if opts.BuildContext != "" {
		// Use the provided directory as-is.
		buildDir = opts.BuildContext
		cleanup = func() {}
	} else {
		// Write Dockerfile content to a temp directory.
		tmp, err2 := os.MkdirTemp("", "burst-docker-*")
		if err2 != nil {
			return "", fmt.Errorf("creating temp dir: %w", err2)
		}
		buildDir = tmp
		cleanup = func() { os.RemoveAll(tmp) }
		if err2 := os.WriteFile(tmp+"/Dockerfile", []byte(opts.Dockerfile), 0600); err2 != nil {
			cleanup()
			return "", fmt.Errorf("writing Dockerfile: %w", err2)
		}
	}
	defer cleanup()

	// Build the image for the task's platform. Without --platform, Docker and
	// Podman build for the host's, e.g. linux/arm64 on Apple Silicon.
	buildArgs := []string{"build", "--platform", opts.Platform(), "-t", uri}
	if opts.DockerfilePath != "" {
		buildArgs = append(buildArgs, "-f", opts.DockerfilePath)
	}
	for k, v := range opts.BuildArgs {
		buildArgs = append(buildArgs, "--build-arg", k+"="+v)
	}
	buildArgs = append(buildArgs, buildDir)
	if err := runCommand(ctx, containerCLI(ctx), buildArgs, nil, w, "[docker] "); err != nil {
		return "", fmt.Errorf("docker build: %w", err)
	}

	// Login to ECR.
	password, err := ecrc.AuthToken(ctx)
	if err != nil {
		return "", fmt.Errorf("getting ECR auth token: %w", err)
	}
	loginArgs := []string{"login", "--username", "AWS", "--password-stdin", opts.ECRBaseURI}
	if err := runCommand(ctx, containerCLI(ctx), loginArgs, strings.NewReader(password), w, "[ecr] "); err != nil {
		return "", fmt.Errorf("docker login: %w", err)
	}

	// Push image.
	if err := runCommand(ctx, containerCLI(ctx), []string{"push", uri}, nil, w, "[ecr] "); err != nil {
		return "", fmt.Errorf("docker push: %w", err)
	}

	return uri, nil
}

// runCommand runs an external command, prefixing each output line with prefix
// and writing to w. stdin may be nil.
func runCommand(ctx context.Context, name string, args []string, stdin io.Reader, w io.Writer, prefix string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	// Stream stdout and stderr to w with prefix.
	done := make(chan struct{}, 2)
	streamLines := func(r io.Reader) {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			fmt.Fprintf(w, "%s%s\n", prefix, sc.Text())
		}
		done <- struct{}{}
	}
	go streamLines(stdout)
	go streamLines(stderr)
	<-done
	<-done

	return cmd.Wait()
}
