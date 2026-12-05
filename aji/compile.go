package aji

import (
	"bufio"
	"context"
	"crypto/sha256"
	"debug/elf"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	internalaws "github.com/scttfrdmn/burst-core/internal/aws"
)

// EnvHash returns a SHA256 hash derived from the binary's path, modification time, and size.
// Used as the ECR image tag to detect when the binary has changed.
func EnvHash(binaryPath string) (string, error) {
	info, err := os.Stat(binaryPath)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", binaryPath, err)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s:%d:%d", binaryPath, info.ModTime().UnixNano(), info.Size())
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// currentBinaryPath returns the absolute path to the currently running executable,
// with symlinks resolved.
func currentBinaryPath() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("os.Executable: %w", err)
	}
	return filepath.EvalSymlinks(p)
}

// workerRepo is the ECR repository that holds Go worker images.
const workerRepo = "burst-workers-go"

// workerImageTag returns the ECR tag of the worker image for a binary's env
// hash and a CPU architecture: "{envHash}-{arch}", so the amd64 and arm64
// images of a binary coexist in workerRepo.
func workerImageTag(envHash, arch string) string {
	return envHash + "-" + arch
}

// workerImage identifies a worker image: the binary it is built from, that
// binary's env hash, the CPU architecture and the ECR tag.
type workerImage struct {
	binaryPath string // the binary the env hash is computed from
	envHash    string
	arch       string // "amd64" or "arm64"
	tag        string // workerImageTag(envHash, arch)
}

// resolveWorkerImage returns the worker image for binaryPath and arch. An
// empty binaryPath means the running executable and an empty arch means
// amd64. Setup pushes the image under this tag and Map, MapTolerant and
// Submit look it up under it, so all four must resolve it here.
func resolveWorkerImage(binaryPath, arch string) (workerImage, error) {
	if binaryPath == "" {
		p, err := currentBinaryPath()
		if err != nil {
			return workerImage{}, fmt.Errorf("determining binary path: %w", err)
		}
		binaryPath = p
	}
	envHash, err := EnvHash(binaryPath)
	if err != nil {
		return workerImage{}, err
	}
	if arch == "" {
		arch = "amd64"
	}
	return workerImage{
		binaryPath: binaryPath,
		envHash:    envHash,
		arch:       arch,
		tag:        workerImageTag(envHash, arch),
	}, nil
}

// uri returns the image's URI in the ECR registry at ecrBaseURI
// ({account}.dkr.ecr.{region}.amazonaws.com).
func (img workerImage) uri(ecrBaseURI string) string {
	return fmt.Sprintf("%s/%s:%s", ecrBaseURI, workerRepo, img.tag)
}

// platform returns the image's container platform, "linux/{arch}".
func (img workerImage) platform() string {
	return "linux/" + img.arch
}

// imageChecker is the subset of *internalaws.ECRClient used to look up a
// worker image. Tests substitute a fake.
type imageChecker interface {
	ImageManifest(ctx context.Context, repoName, tag string) (internalaws.ImageManifest, bool, error)
}

// imageState is what ECR holds under a worker image's tag.
type imageState int

const (
	imageMissing       imageState = iota // nothing under the tag
	imageWrongPlatform                   // an image index without the image's platform
	imageReady                           // the platform is listed, or the manifest does not say
)

// lookupWorkerImage reports what ECR holds under img.tag. For
// imageWrongPlatform it also returns the platforms the image index does list.
//
// The tag alone is not enough: earlier aji versions built images for the host
// platform, so an image built on Apple Silicon can sit under the "-amd64" tag
// as a linux/arm64-only index that X86_64 tasks cannot pull. A
// single-platform manifest does not record its platform (that is in the
// config blob, which is not worth fetching here), so it is trusted.
func lookupWorkerImage(ctx context.Context, ecrc imageChecker, img workerImage) (imageState, []string, error) {
	m, found, err := ecrc.ImageManifest(ctx, workerRepo, img.tag)
	if err != nil {
		return 0, nil, err
	}
	if !found {
		return imageMissing, nil, nil
	}
	platforms, err := m.Platforms()
	if err != nil {
		return 0, nil, fmt.Errorf("image %s:%s: %w", workerRepo, img.tag, err)
	}
	if platforms == nil || slices.Contains(platforms, img.platform()) {
		return imageReady, nil, nil
	}
	return imageWrongPlatform, platforms, nil
}

// wrongPlatformCause describes an image whose index lacks img's platform.
func wrongPlatformCause(img workerImage, platforms []string) string {
	has := "none"
	if len(platforms) > 0 {
		has = strings.Join(platforms, ", ")
	}
	return fmt.Sprintf("image %s:%s has no %s manifest (platforms: %s)", workerRepo, img.tag, img.platform(), has)
}

// verifyWorkerImage returns BurstSetupError if img is not in ECR, or is there
// but not built for its platform, so ECS could not pull it. before completes
// the remediation "run aji.Setup() before ...".
func verifyWorkerImage(ctx context.Context, ecrc imageChecker, img workerImage, before string) error {
	state, platforms, err := lookupWorkerImage(ctx, ecrc, img)
	if err != nil {
		return fmt.Errorf("checking ECR image: %w", err)
	}
	switch state {
	case imageMissing:
		return &BurstSetupError{
			Step:        "verify ECR image",
			Cause:       fmt.Sprintf("no image with tag %s in %s", img.tag, workerRepo),
			Remediation: "run aji.Setup() before " + before,
		}
	case imageWrongPlatform:
		return &BurstSetupError{
			Step:        "verify ECR image",
			Cause:       wrongPlatformCause(img, platforms) + ", so ECS tasks cannot pull it",
			Remediation: "run aji.Setup() again to rebuild it for " + img.platform(),
		}
	}
	return nil
}

// workerRegistry is the subset of *internalaws.ECRClient used to build and
// push a worker image. Tests substitute a fake.
type workerRegistry interface {
	imageChecker
	BaseURI() string
	CreateRepository(ctx context.Context, name string) (string, error)
	AuthToken(ctx context.Context) (string, error)
}

// BuildWorkerBinary cross-compiles the Go package at pkgDir for linux/{arch}.
// arch must be "amd64" or "arm64". CGO is disabled.
func BuildWorkerBinary(ctx context.Context, pkgDir, outPath, arch string) error {
	if arch == "" {
		arch = "amd64"
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-o", outPath, ".")
	cmd.Dir = pkgDir
	cmd.Env = append(os.Environ(),
		"GOOS=linux",
		"GOARCH="+arch,
		"CGO_ENABLED=0",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("cross-compiling for linux/%s: %w\n%s", arch, err, out)
	}
	return nil
}

// workerBinaryName is the worker binary's file name in the image build
// context, for every architecture. The image runs it as /worker.
const workerBinaryName = "worker"

// WorkerDockerfile returns the Dockerfile for the worker image.
// Uses distroless/static to provide CA certificates (required for TLS to AWS APIs)
// while keeping the image small (~4MB) with no shell or package manager.
// It only copies in the static binary, so building it for an architecture
// other than the host's needs no emulation.
func WorkerDockerfile() string {
	return `FROM gcr.io/distroless/static:nonroot
COPY ` + workerBinaryName + ` /worker
ENTRYPOINT ["/worker", "--aji-worker"]
`
}

// buildAndPushWorkerImage cross-compiles img's binary for linux/{img.arch},
// packages it into a distroless image built for that platform, and pushes it
// to ECR as img.tag. Returns the full ECR image URI. Skips the build if ECR
// already has the tag for the right platform; an image under the tag that
// lacks the platform is rebuilt and the tag overwritten (burst-workers-*
// repositories have mutable tags).
func buildAndPushWorkerImage(ctx context.Context, ecrc workerRegistry, img workerImage, w io.Writer) (string, error) {
	binaryPath, arch := img.binaryPath, img.arch
	imageURI := img.uri(ecrc.BaseURI())

	state, platforms, err := lookupWorkerImage(ctx, ecrc, img)
	if err != nil {
		return "", fmt.Errorf("checking ECR for existing image: %w", err)
	}
	switch state {
	case imageReady:
		return imageURI, nil
	case imageWrongPlatform:
		fmt.Fprintf(w, "[aji] ECR %s; rebuilding it for %s and overwriting the tag\n",
			wrongPlatformCause(img, platforms), img.platform())
	}

	if _, err := ecrc.CreateRepository(ctx, workerRepo); err != nil {
		return "", fmt.Errorf("creating ECR repository: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "aji-docker-*")
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	// If binaryPath already points at a linux/{arch} binary (e.g. from go test -c
	// with GOOS=linux), copy it directly; otherwise cross-compile from source.
	workerBin := filepath.Join(tmpDir, workerBinaryName)
	if isPrebuiltForArch(binaryPath, arch) {
		fmt.Fprintf(w, "[aji] Using pre-built linux/%s binary: %s\n", arch, binaryPath)
		if err := copyFile(binaryPath, workerBin); err != nil {
			return "", fmt.Errorf("copying pre-built binary: %w", err)
		}
	} else {
		pkgDir := filepath.Dir(binaryPath)
		fmt.Fprintf(w, "[aji] Cross-compiling worker binary for linux/%s...\n", arch)
		if err := BuildWorkerBinary(ctx, pkgDir, workerBin, arch); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(workerBin, 0755); err != nil {
		return "", fmt.Errorf("chmod worker binary: %w", err)
	}

	// Write Dockerfile
	dfPath := filepath.Join(tmpDir, "Dockerfile")
	if err := os.WriteFile(dfPath, []byte(WorkerDockerfile()), 0600); err != nil {
		return "", fmt.Errorf("writing Dockerfile: %w", err)
	}

	// Build the image for the task's platform, not the host's: on Apple
	// Silicon an image built without --platform is linux/arm64 only.
	buildArgs := []string{"build", "--platform", img.platform(), "-t", imageURI, tmpDir}
	if err := runDockerCmd(ctx, buildArgs, nil, w, "[docker] "); err != nil {
		return "", fmt.Errorf("docker build: %w", err)
	}

	// ECR login
	password, err := ecrc.AuthToken(ctx)
	if err != nil {
		return "", fmt.Errorf("ECR auth token: %w", err)
	}
	if err := runDockerCmd(ctx, []string{"login", "--username", "AWS", "--password-stdin", ecrc.BaseURI()},
		strings.NewReader(password), w, "[ecr] "); err != nil {
		return "", fmt.Errorf("docker login: %w", err)
	}

	// Push image
	if err := runDockerCmd(ctx, []string{"push", imageURI}, nil, w, "[ecr] "); err != nil {
		return "", fmt.Errorf("docker push: %w", err)
	}

	fmt.Fprintf(w, "✓ Image pushed: %s\n", imageURI)
	return imageURI, nil
}

// containerCLI returns the container CLI to use: "docker" if it's in PATH and
// reachable, otherwise "podman" if available. Falls back to "docker" so errors
// surface with a clear message at build time.
func containerCLI(ctx context.Context) string {
	// Try docker first (also works when Podman exposes /var/run/docker.sock)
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

// runDockerCmd runs a docker/podman subcommand, streaming output to w with the given prefix.
func runDockerCmd(ctx context.Context, args []string, stdin io.Reader, w io.Writer, prefix string) error {
	cli := containerCLI(ctx)
	cmd := exec.CommandContext(ctx, cli, args...)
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
	done := make(chan struct{}, 2)
	stream := func(r io.Reader) {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			fmt.Fprintf(w, "%s%s\n", prefix, sc.Text())
		}
		done <- struct{}{}
	}
	go stream(stdout)
	go stream(stderr)
	<-done
	<-done
	return cmd.Wait()
}

// isPrebuiltForArch reports whether path is an ELF linux binary for the given arch.
func isPrebuiltForArch(path, arch string) bool {
	f, err := elf.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if f.OSABI != elf.ELFOSABI_NONE {
		return false
	}
	switch arch {
	case "arm64":
		return f.Machine == elf.EM_AARCH64
	default: // amd64
		return f.Machine == elf.EM_X86_64
	}
}

// copyFile copies src to dst, preserving permissions.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
