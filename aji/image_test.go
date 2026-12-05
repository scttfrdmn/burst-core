package aji

import (
	"context"
	"debug/elf"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	internalaws "github.com/scttfrdmn/burst-core/internal/aws"
)

// writeBinary writes a stand-in worker binary and returns its path. Distinct
// contents give distinct env hashes.
func writeBinary(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// writeLinuxELF writes the ELF header of a linux binary for arch ("amd64" or
// "arm64"), enough for isPrebuiltForArch, so Setup copies it instead of
// cross-compiling.
func writeLinuxELF(t *testing.T, arch string) string {
	t.Helper()
	machine := elf.EM_X86_64
	if arch == "arm64" {
		machine = elf.EM_AARCH64
	}
	hdr := elf.Header64{
		Type:      uint16(elf.ET_EXEC),
		Machine:   uint16(machine),
		Version:   uint32(elf.EV_CURRENT),
		Ehsize:    64,
		Phentsize: 56,
		Shentsize: 64,
	}
	copy(hdr.Ident[:], elf.ELFMAG)
	hdr.Ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	hdr.Ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	hdr.Ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	hdr.Ident[elf.EI_OSABI] = byte(elf.ELFOSABI_NONE)

	p := filepath.Join(t.TempDir(), "worker-"+arch)
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := binary.Write(f, binary.LittleEndian, &hdr); err != nil {
		t.Fatal(err)
	}
	return p
}

func mustEnvHash(t *testing.T, p string) string {
	t.Helper()
	h, err := EnvHash(p)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestResolveWorkerImage(t *testing.T) {
	bin := writeBinary(t, "worker", "linux worker binary")
	binHash := mustEnvHash(t, bin)
	self, err := currentBinaryPath()
	if err != nil {
		t.Fatal(err)
	}
	selfHash := mustEnvHash(t, self)

	tests := []struct {
		name               string
		binaryPath, arch   string
		wantPath, wantHash string
		wantArch, wantTag  string
	}{
		{"defaults to the running binary and amd64", "", "", self, selfHash, "amd64", selfHash + "-amd64"},
		{"arm64", "", "arm64", self, selfHash, "arm64", selfHash + "-arm64"},
		{"binary path override is hashed", bin, "", bin, binHash, "amd64", binHash + "-amd64"},
		{"binary path override with arm64", bin, "arm64", bin, binHash, "arm64", binHash + "-arm64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			img, err := resolveWorkerImage(tt.binaryPath, tt.arch)
			if err != nil {
				t.Fatalf("resolveWorkerImage: %v", err)
			}
			want := workerImage{binaryPath: tt.wantPath, envHash: tt.wantHash, arch: tt.wantArch, tag: tt.wantTag}
			if img != want {
				t.Errorf("resolveWorkerImage(%q, %q) = %+v, want %+v", tt.binaryPath, tt.arch, img, want)
			}
			if got, want := img.platform(), "linux/"+tt.wantArch; got != want {
				t.Errorf("platform() = %q, want %q", got, want)
			}
		})
	}
	if binHash == selfHash {
		t.Fatal("test binary and running binary have the same env hash")
	}
}

func TestResolveWorkerImage_missingBinary(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-binary")
	if _, err := resolveWorkerImage(missing, ""); err == nil {
		t.Fatal("expected an error for a missing binary")
	}
}

func TestWorkerImageURI(t *testing.T) {
	img := workerImage{tag: "abc123-arm64"}
	const want = "123456789012.dkr.ecr.us-east-1.amazonaws.com/burst-workers-go:abc123-arm64"
	if got := img.uri("123456789012.dkr.ecr.us-east-1.amazonaws.com"); got != want {
		t.Errorf("uri = %q, want %q", got, want)
	}
}

func TestWorkerDockerfile(t *testing.T) {
	df := WorkerDockerfile()
	if !strings.Contains(df, "COPY "+workerBinaryName+" /worker\n") {
		t.Errorf("Dockerfile does not copy %q to /worker:\n%s", workerBinaryName, df)
	}
	if strings.Contains(df, "amd64") || strings.Contains(df, "arm64") {
		t.Errorf("Dockerfile names an architecture; it is shared by amd64 and arm64:\n%s", df)
	}
}

// ociIndex returns an image index the way BuildKit pushes it: one manifest
// per platform ("os/arch") followed by an attestation manifest.
func ociIndex(platforms ...string) internalaws.ImageManifest {
	type platform struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	}
	type descriptor struct {
		MediaType   string            `json:"mediaType"`
		Digest      string            `json:"digest"`
		Annotations map[string]string `json:"annotations,omitempty"`
		Platform    platform          `json:"platform"`
	}
	var ds []descriptor
	for i, p := range platforms {
		goos, goarch, _ := strings.Cut(p, "/")
		ds = append(ds, descriptor{
			MediaType: internalaws.MediaTypeOCIManifest,
			Digest:    fmt.Sprintf("sha256:%064d", i),
			Platform:  platform{OS: goos, Architecture: goarch},
		})
	}
	ds = append(ds, descriptor{
		MediaType:   internalaws.MediaTypeOCIManifest,
		Digest:      fmt.Sprintf("sha256:%064d", 99),
		Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest"},
		Platform:    platform{OS: "unknown", Architecture: "unknown"},
	})
	body, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     internalaws.MediaTypeOCIIndex,
		"manifests":     ds,
	})
	if err != nil {
		panic(err)
	}
	return internalaws.ImageManifest{MediaType: internalaws.MediaTypeOCIIndex, Body: string(body)}
}

// singleManifest is a single-platform Docker v2 manifest, as Podman or
// Docker's classic image store push. It does not say which platform it is.
var singleManifest = internalaws.ImageManifest{
	MediaType: internalaws.MediaTypeDockerManifest,
	Body: `{"schemaVersion": 2, "mediaType": "application/vnd.docker.distribution.manifest.v2+json",
  "config": {"mediaType": "application/vnd.docker.container.image.v1+json", "digest": "sha256:1", "size": 1},
  "layers": []}`,
}

// fakeRegistry is an in-memory ECR. It records the image tags asked about.
type fakeRegistry struct {
	images    map[string]internalaws.ImageManifest // manifests by tag in workerRepo
	lookupErr error
	authToken string   // "" makes AuthToken fail
	asked     []string // "repo:tag" per ImageManifest call
	created   []string // repositories passed to CreateRepository
}

func (f *fakeRegistry) ImageManifest(_ context.Context, repoName, tag string) (internalaws.ImageManifest, bool, error) {
	f.asked = append(f.asked, repoName+":"+tag)
	if f.lookupErr != nil {
		return internalaws.ImageManifest{}, false, f.lookupErr
	}
	if repoName != workerRepo {
		return internalaws.ImageManifest{}, false, nil
	}
	m, ok := f.images[tag]
	return m, ok, nil
}

func (f *fakeRegistry) BaseURI() string { return "123456789012.dkr.ecr.us-east-1.amazonaws.com" }

func (f *fakeRegistry) CreateRepository(_ context.Context, name string) (string, error) {
	f.created = append(f.created, name)
	return f.BaseURI() + "/" + name, nil
}

func (f *fakeRegistry) AuthToken(context.Context) (string, error) {
	if f.authToken == "" {
		return "", errors.New("fakeRegistry: no docker in unit tests")
	}
	return f.authToken, nil
}

func TestLookupWorkerImage(t *testing.T) {
	amd64 := workerImage{envHash: "abc123", arch: "amd64", tag: "abc123-amd64"}
	arm64 := workerImage{envHash: "abc123", arch: "arm64", tag: "abc123-arm64"}

	tests := []struct {
		name          string
		img           workerImage
		images        map[string]internalaws.ImageManifest
		wantState     imageState
		wantPlatforms []string
	}{
		{"missing", amd64, nil, imageMissing, nil},
		{"only the other arch's tag", amd64, map[string]internalaws.ImageManifest{"abc123-arm64": ociIndex("linux/arm64")}, imageMissing, nil},
		{"index with linux/amd64", amd64, map[string]internalaws.ImageManifest{"abc123-amd64": ociIndex("linux/amd64")}, imageReady, nil},
		{"index with linux/arm64", arm64, map[string]internalaws.ImageManifest{"abc123-arm64": ociIndex("linux/arm64")}, imageReady, nil},
		{"multi-platform index", arm64, map[string]internalaws.ImageManifest{"abc123-arm64": ociIndex("linux/amd64", "linux/arm64")}, imageReady, nil},
		// What aji pushed from Apple Silicon before --platform (#77).
		{"amd64 tag holding a linux/arm64 index", amd64, map[string]internalaws.ImageManifest{"abc123-amd64": ociIndex("linux/arm64")}, imageWrongPlatform, []string{"linux/arm64"}},
		{"arm64 tag holding a linux/amd64 index", arm64, map[string]internalaws.ImageManifest{"abc123-arm64": ociIndex("linux/amd64")}, imageWrongPlatform, []string{"linux/amd64"}},
		{"index with only an attestation", amd64, map[string]internalaws.ImageManifest{"abc123-amd64": ociIndex()}, imageWrongPlatform, []string{}},
		{"single manifest is trusted", amd64, map[string]internalaws.ImageManifest{"abc123-amd64": singleManifest}, imageReady, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &fakeRegistry{images: tt.images}
			state, platforms, err := lookupWorkerImage(context.Background(), reg, tt.img)
			if err != nil {
				t.Fatalf("lookupWorkerImage: %v", err)
			}
			if state != tt.wantState || !slices.Equal(platforms, tt.wantPlatforms) {
				t.Errorf("lookupWorkerImage = %v, %v; want %v, %v", state, platforms, tt.wantState, tt.wantPlatforms)
			}
			if want := []string{"burst-workers-go:" + tt.img.tag}; !slices.Equal(reg.asked, want) {
				t.Errorf("ImageManifest calls = %v, want %v", reg.asked, want)
			}
		})
	}

	t.Run("unparseable manifest", func(t *testing.T) {
		reg := &fakeRegistry{images: map[string]internalaws.ImageManifest{
			"abc123-amd64": {MediaType: internalaws.MediaTypeOCIIndex, Body: "{"},
		}}
		if _, _, err := lookupWorkerImage(context.Background(), reg, amd64); err == nil {
			t.Fatal("expected an error for a manifest that is not JSON")
		}
	})
}

func TestVerifyWorkerImage(t *testing.T) {
	img := workerImage{envHash: "abc123", arch: "arm64", tag: "abc123-arm64"}

	t.Run("present", func(t *testing.T) {
		ecr := &fakeRegistry{images: map[string]internalaws.ImageManifest{"abc123-arm64": ociIndex("linux/arm64")}}
		if err := verifyWorkerImage(context.Background(), ecr, img, "calling Map()"); err != nil {
			t.Fatalf("verifyWorkerImage: %v", err)
		}
		if want := []string{"burst-workers-go:abc123-arm64"}; !slices.Equal(ecr.asked, want) {
			t.Errorf("ImageManifest calls = %v, want %v", ecr.asked, want)
		}
	})

	t.Run("missing", func(t *testing.T) {
		// Only the amd64 image of the same binary is present.
		ecr := &fakeRegistry{images: map[string]internalaws.ImageManifest{"abc123-amd64": ociIndex("linux/amd64")}}
		err := verifyWorkerImage(context.Background(), ecr, img, "submitting work")
		var se *BurstSetupError
		if !errors.As(err, &se) {
			t.Fatalf("expected BurstSetupError, got %T: %v", err, err)
		}
		if !strings.Contains(se.Cause, "abc123-arm64") {
			t.Errorf("Cause %q does not name the tag", se.Cause)
		}
		if se.Remediation != "run aji.Setup() before submitting work" {
			t.Errorf("Remediation = %q", se.Remediation)
		}
	})

	t.Run("wrong platform", func(t *testing.T) {
		ecr := &fakeRegistry{images: map[string]internalaws.ImageManifest{"abc123-arm64": ociIndex("linux/amd64")}}
		err := verifyWorkerImage(context.Background(), ecr, img, "calling Map()")
		var se *BurstSetupError
		if !errors.As(err, &se) {
			t.Fatalf("expected BurstSetupError, got %T: %v", err, err)
		}
		const wantCause = "image burst-workers-go:abc123-arm64 has no linux/arm64 manifest (platforms: linux/amd64), so ECS tasks cannot pull it"
		if se.Cause != wantCause {
			t.Errorf("Cause = %q, want %q", se.Cause, wantCause)
		}
		if se.Remediation != "run aji.Setup() again to rebuild it for linux/arm64" {
			t.Errorf("Remediation = %q", se.Remediation)
		}
	})

	t.Run("attestation only", func(t *testing.T) {
		ecr := &fakeRegistry{images: map[string]internalaws.ImageManifest{"abc123-arm64": ociIndex()}}
		err := verifyWorkerImage(context.Background(), ecr, img, "calling Map()")
		var se *BurstSetupError
		if !errors.As(err, &se) {
			t.Fatalf("expected BurstSetupError, got %T: %v", err, err)
		}
		if !strings.Contains(se.Cause, "(platforms: none)") {
			t.Errorf("Cause = %q, want it to say the index has no platforms", se.Cause)
		}
	})

	t.Run("ECR error", func(t *testing.T) {
		boom := errors.New("throttled")
		ecr := &fakeRegistry{lookupErr: boom}
		err := verifyWorkerImage(context.Background(), ecr, img, "calling Map()")
		if !errors.Is(err, boom) {
			t.Fatalf("expected the ECR error to be wrapped, got %v", err)
		}
		var se *BurstSetupError
		if errors.As(err, &se) {
			t.Error("an ECR error must not be reported as a missing image")
		}
	})
}

// TestSetupAndVerifyAgreeOnTag checks that the tag Setup pushes, through
// buildAndPushWorkerImage, is the tag Map, MapTolerant and Submit look up.
func TestSetupAndVerifyAgreeOnTag(t *testing.T) {
	bin := writeBinary(t, "worker", "linux worker binary")
	for _, arch := range []string{"", "amd64", "arm64"} {
		t.Run("arch="+arch, func(t *testing.T) {
			img, err := resolveWorkerImage(bin, arch)
			if err != nil {
				t.Fatal(err)
			}
			// The image is already pushed, so Setup stops after the lookup.
			reg := &fakeRegistry{images: map[string]internalaws.ImageManifest{img.tag: ociIndex(img.platform())}}
			uri, err := buildAndPushWorkerImage(context.Background(), reg, img, &strings.Builder{})
			if err != nil {
				t.Fatalf("buildAndPushWorkerImage: %v", err)
			}
			if err := verifyWorkerImage(context.Background(), reg, img, "calling Map()"); err != nil {
				t.Fatalf("verifyWorkerImage: %v", err)
			}
			if len(reg.asked) != 2 || reg.asked[0] != reg.asked[1] {
				t.Fatalf("Setup and the lookup asked ECR for %v, want the same tag twice", reg.asked)
			}
			if !strings.HasSuffix(uri, ":"+img.tag) || uri != img.uri(reg.BaseURI()) {
				t.Errorf("Setup image URI = %q, want tag %q", uri, img.tag)
			}
			if len(reg.created) != 0 {
				t.Errorf("Setup created repositories %v for an image that exists", reg.created)
			}
		})
	}
}

// fakeContainerCLI writes a fake docker or podman into dir. Unless it is
// unreachable, it answers the "docker info" probe and appends every other
// command line to the returned log; for "build" it also appends the build
// context's file names to the returned context log. An unreachable fake
// fails every command, the probe included.
func fakeContainerCLI(t *testing.T, dir, name string, unreachable bool) (logPath, ctxPath string) {
	t.Helper()
	logPath = filepath.Join(dir, name+".log")
	ctxPath = filepath.Join(dir, name+".ctx")
	script := "#!/bin/sh\nexit 1\n"
	if !unreachable {
		// Builtins only: PATH holds nothing but the fakes.
		script = fmt.Sprintf(`#!/bin/sh
[ "$1" = info ] && exit 0
echo "$*" >> %q
if [ "$1" = build ]; then
  for a in "$@"; do last="$a"; done
  for f in "$last"/*; do echo "${f##*/}"; done >> %q
fi
exit 0
`, logPath, ctxPath)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return logPath, ctxPath
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// TestBuildAndPushWorkerImage_buildsForPlatform covers Setup with no usable
// image under the tag: it builds with --platform linux/{arch}, logs in and
// pushes, overwriting an image built for the wrong platform (#77).
func TestBuildAndPushWorkerImage_buildsForPlatform(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell-script fake docker")
	}
	tests := []struct {
		name        string
		arch        string
		existing    *internalaws.ImageManifest // under the image's tag
		wantRebuild bool
	}{
		{"amd64, missing", "amd64", nil, false},
		{"arm64, missing", "arm64", nil, false},
		{"amd64 tag holding a linux/arm64 index", "amd64", ptr(ociIndex("linux/arm64")), true},
		{"arm64 tag holding a linux/amd64 index", "arm64", ptr(ociIndex("linux/amd64")), true},
		{"amd64 tag holding only an attestation", "amd64", ptr(ociIndex()), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath, ctxPath := fakeContainerCLI(t, dir, "docker", false)
			t.Setenv("PATH", dir)

			img, err := resolveWorkerImage(writeLinuxELF(t, tt.arch), tt.arch)
			if err != nil {
				t.Fatal(err)
			}
			reg := &fakeRegistry{images: map[string]internalaws.ImageManifest{}, authToken: "secret"}
			if tt.existing != nil {
				reg.images[img.tag] = *tt.existing
			}
			var out strings.Builder
			uri, err := buildAndPushWorkerImage(context.Background(), reg, img, &out)
			if err != nil {
				t.Fatalf("buildAndPushWorkerImage: %v\n%s", err, out.String())
			}
			if uri != img.uri(reg.BaseURI()) {
				t.Errorf("uri = %q, want %q", uri, img.uri(reg.BaseURI()))
			}
			if !slices.Equal(reg.created, []string{workerRepo}) {
				t.Errorf("CreateRepository calls = %v, want [%s]", reg.created, workerRepo)
			}

			want := []string{
				"build --platform linux/" + tt.arch + " -t " + uri + " ",
				"login --username AWS --password-stdin " + reg.BaseURI(),
				"push " + uri,
			}
			got := readLines(t, logPath)
			if len(got) != len(want) {
				t.Fatalf("docker commands = %q, want %d commands like %q", got, len(want), want)
			}
			if !strings.HasPrefix(got[0], want[0]) {
				t.Errorf("docker build = %q, want prefix %q", got[0], want[0])
			}
			if got[1] != want[1] || got[2] != want[2] {
				t.Errorf("docker login and push = %q, want %q", got[1:], want[1:])
			}
			if ctx := readLines(t, ctxPath); !slices.Equal(ctx, []string{"Dockerfile", workerBinaryName}) {
				t.Errorf("build context = %v, want [Dockerfile %s]", ctx, workerBinaryName)
			}

			rebuildLine := "rebuilding it for linux/" + tt.arch + " and overwriting the tag"
			if got := strings.Contains(out.String(), rebuildLine); got != tt.wantRebuild {
				t.Errorf("output says %q: %v, want %v\n%s", rebuildLine, got, tt.wantRebuild, out.String())
			}
		})
	}
}

// TestBuildAndPushWorkerImage_skipsReadyImage checks that Setup does not
// build when the tag already holds an image it can use.
func TestBuildAndPushWorkerImage_skipsReadyImage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell-script fake docker")
	}
	tests := []struct {
		name     string
		existing internalaws.ImageManifest
	}{
		{"index with the platform", ociIndex("linux/amd64")},
		{"multi-platform index", ociIndex("linux/arm64", "linux/amd64")},
		{"single manifest", singleManifest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath, _ := fakeContainerCLI(t, dir, "docker", false)
			t.Setenv("PATH", dir)

			img, err := resolveWorkerImage(writeLinuxELF(t, "amd64"), "amd64")
			if err != nil {
				t.Fatal(err)
			}
			reg := &fakeRegistry{images: map[string]internalaws.ImageManifest{img.tag: tt.existing}, authToken: "secret"}
			if _, err := buildAndPushWorkerImage(context.Background(), reg, img, &strings.Builder{}); err != nil {
				t.Fatalf("buildAndPushWorkerImage: %v", err)
			}
			if got := readLines(t, logPath); got != nil {
				t.Errorf("docker ran %q for an image that is ready", got)
			}
			if len(reg.created) != 0 {
				t.Errorf("CreateRepository calls = %v, want none", reg.created)
			}
		})
	}
}

// TestBuildAndPushWorkerImage_podman checks that the podman fallback gets
// the same --platform build.
func TestBuildAndPushWorkerImage_podman(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell-script fakes")
	}
	dir := t.TempDir()
	fakeContainerCLI(t, dir, "docker", true)
	podmanLog, _ := fakeContainerCLI(t, dir, "podman", false)
	t.Setenv("PATH", dir)

	img, err := resolveWorkerImage(writeLinuxELF(t, "arm64"), "arm64")
	if err != nil {
		t.Fatal(err)
	}
	reg := &fakeRegistry{authToken: "secret"}
	uri, err := buildAndPushWorkerImage(context.Background(), reg, img, &strings.Builder{})
	if err != nil {
		t.Fatalf("buildAndPushWorkerImage: %v", err)
	}
	got := readLines(t, podmanLog)
	if len(got) != 3 || !strings.HasPrefix(got[0], "build --platform linux/arm64 -t "+uri+" ") || got[2] != "push "+uri {
		t.Errorf("podman commands = %q, want build --platform linux/arm64, login and push", got)
	}
}

func ptr[T any](v T) *T { return &v }
