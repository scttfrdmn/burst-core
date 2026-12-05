package aws

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"

	"github.com/scttfrdmn/burst-core/pkg/protocol"
)

type mockECR struct {
	describeRepositoriesFn  func(context.Context, *ecr.DescribeRepositoriesInput, ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error)
	createRepositoryFn      func(context.Context, *ecr.CreateRepositoryInput, ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error)
	deleteRepositoryFn      func(context.Context, *ecr.DeleteRepositoryInput, ...func(*ecr.Options)) (*ecr.DeleteRepositoryOutput, error)
	describeImagesFn        func(context.Context, *ecr.DescribeImagesInput, ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error)
	getAuthorizationTokenFn func(context.Context, *ecr.GetAuthorizationTokenInput, ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error)
	batchDeleteImageFn      func(context.Context, *ecr.BatchDeleteImageInput, ...func(*ecr.Options)) (*ecr.BatchDeleteImageOutput, error)
	batchGetImageFn         func(context.Context, *ecr.BatchGetImageInput, ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error)
}

func (m *mockECR) DescribeRepositories(ctx context.Context, in *ecr.DescribeRepositoriesInput, opts ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
	return m.describeRepositoriesFn(ctx, in, opts...)
}
func (m *mockECR) CreateRepository(ctx context.Context, in *ecr.CreateRepositoryInput, opts ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error) {
	return m.createRepositoryFn(ctx, in, opts...)
}
func (m *mockECR) DeleteRepository(ctx context.Context, in *ecr.DeleteRepositoryInput, opts ...func(*ecr.Options)) (*ecr.DeleteRepositoryOutput, error) {
	if m.deleteRepositoryFn != nil {
		return m.deleteRepositoryFn(ctx, in, opts...)
	}
	return &ecr.DeleteRepositoryOutput{}, nil
}
func (m *mockECR) DescribeImages(ctx context.Context, in *ecr.DescribeImagesInput, opts ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	return m.describeImagesFn(ctx, in, opts...)
}
func (m *mockECR) GetAuthorizationToken(ctx context.Context, in *ecr.GetAuthorizationTokenInput, opts ...func(*ecr.Options)) (*ecr.GetAuthorizationTokenOutput, error) {
	return m.getAuthorizationTokenFn(ctx, in, opts...)
}
func (m *mockECR) BatchDeleteImage(ctx context.Context, in *ecr.BatchDeleteImageInput, opts ...func(*ecr.Options)) (*ecr.BatchDeleteImageOutput, error) {
	if m.batchDeleteImageFn != nil {
		return m.batchDeleteImageFn(ctx, in, opts...)
	}
	return &ecr.BatchDeleteImageOutput{}, nil
}
func (m *mockECR) BatchGetImage(ctx context.Context, in *ecr.BatchGetImageInput, opts ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
	return m.batchGetImageFn(ctx, in, opts...)
}

func TestCreateRepository_alreadyExists(t *testing.T) {
	const uri = "123.dkr.ecr.us-east-1.amazonaws.com/burst-workers-python"
	c := &ECRClient{client: &mockECR{
		describeRepositoriesFn: func(_ context.Context, _ *ecr.DescribeRepositoriesInput, _ ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
			return &ecr.DescribeRepositoriesOutput{
				Repositories: []types.Repository{
					{RepositoryUri: aws.String(uri)},
				},
			}, nil
		},
		createRepositoryFn: func(_ context.Context, _ *ecr.CreateRepositoryInput, _ ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error) {
			t.Fatal("CreateRepository should not be called")
			return nil, nil
		},
	}, accountID: "123", region: "us-east-1"}

	got, err := c.CreateRepository(context.Background(), "burst-workers-python")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != uri {
		t.Errorf("got %q, want %q", got, uri)
	}
}

func TestCreateRepository_new(t *testing.T) {
	const uri = "123.dkr.ecr.us-east-1.amazonaws.com/burst-workers-go"
	c := &ECRClient{client: &mockECR{
		describeRepositoriesFn: func(_ context.Context, _ *ecr.DescribeRepositoriesInput, _ ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
			return nil, &types.RepositoryNotFoundException{}
		},
		createRepositoryFn: func(_ context.Context, _ *ecr.CreateRepositoryInput, _ ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error) {
			return &ecr.CreateRepositoryOutput{
				Repository: &types.Repository{RepositoryUri: aws.String(uri)},
			}, nil
		},
	}, accountID: "123", region: "us-east-1"}

	got, err := c.CreateRepository(context.Background(), "burst-workers-go")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != uri {
		t.Errorf("got %q, want %q", got, uri)
	}
}

func TestCreateRepository_createFails(t *testing.T) {
	c := &ECRClient{client: &mockECR{
		describeRepositoriesFn: func(_ context.Context, _ *ecr.DescribeRepositoriesInput, _ ...func(*ecr.Options)) (*ecr.DescribeRepositoriesOutput, error) {
			return nil, &types.RepositoryNotFoundException{}
		},
		createRepositoryFn: func(_ context.Context, _ *ecr.CreateRepositoryInput, _ ...func(*ecr.Options)) (*ecr.CreateRepositoryOutput, error) {
			return nil, errors.New("AccessDenied")
		},
	}, accountID: "123", region: "us-east-1"}

	_, err := c.CreateRepository(context.Background(), "burst-workers-go")
	var setupErr *protocol.BurstSetupError
	if !errors.As(err, &setupErr) {
		t.Errorf("expected BurstSetupError, got %T: %v", err, err)
	}
}

func TestImageExists_true(t *testing.T) {
	c := &ECRClient{client: &mockECR{
		describeImagesFn: func(_ context.Context, _ *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
			return &ecr.DescribeImagesOutput{
				ImageDetails: []types.ImageDetail{{ImageTags: []string{"sha256:abc123"}}},
			}, nil
		},
	}, accountID: "123", region: "us-east-1"}

	exists, err := c.ImageExists(context.Background(), "burst-workers-python", "sha256:abc123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Error("expected image to exist")
	}
}

func TestImageExists_false(t *testing.T) {
	c := &ECRClient{client: &mockECR{
		describeImagesFn: func(_ context.Context, _ *ecr.DescribeImagesInput, _ ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
			return nil, &types.ImageNotFoundException{}
		},
	}, accountID: "123", region: "us-east-1"}

	exists, err := c.ImageExists(context.Background(), "burst-workers-python", "sha256:missing")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exists {
		t.Error("expected image to not exist")
	}
}

func TestBaseURI(t *testing.T) {
	c := &ECRClient{accountID: "123456789012", region: "us-west-2"}
	want := "123456789012.dkr.ecr.us-west-2.amazonaws.com"
	if got := c.BaseURI(); got != want {
		t.Errorf("BaseURI() = %q, want %q", got, want)
	}
}

// Manifests in the shape ECR returns them, trimmed to the fields that matter.
// indexArm64WithAttestation is what `docker build` without --platform pushed
// from an Apple Silicon host: one linux/arm64 manifest plus BuildKit's
// attestation manifest.
const (
	indexArm64WithAttestation = `{
  "schemaVersion": 2,
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "manifests": [
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:aaa", "size": 1033,
     "platform": {"architecture": "arm64", "os": "linux"}},
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:bbb", "size": 566,
     "annotations": {"vnd.docker.reference.digest": "sha256:aaa", "vnd.docker.reference.type": "attestation-manifest"},
     "platform": {"architecture": "unknown", "os": "unknown"}}
  ]
}`
	indexAmd64WithAttestation = `{
  "schemaVersion": 2,
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "manifests": [
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:ccc", "size": 1033,
     "platform": {"architecture": "amd64", "os": "linux"}},
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:ddd", "size": 566,
     "annotations": {"vnd.docker.reference.digest": "sha256:ccc", "vnd.docker.reference.type": "attestation-manifest"},
     "platform": {"architecture": "unknown", "os": "unknown"}}
  ]
}`
	indexAttestationOnly = `{
  "schemaVersion": 2,
  "mediaType": "application/vnd.oci.image.index.v1+json",
  "manifests": [
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:bbb", "size": 566,
     "annotations": {"vnd.docker.reference.type": "attestation-manifest"},
     "platform": {"architecture": "unknown", "os": "unknown"}}
  ]
}`
	dockerManifestList = `{
  "schemaVersion": 2,
  "mediaType": "application/vnd.docker.distribution.manifest.list.v2+json",
  "manifests": [
    {"mediaType": "application/vnd.docker.distribution.manifest.v2+json", "digest": "sha256:eee", "size": 528,
     "platform": {"architecture": "amd64", "os": "linux"}},
    {"mediaType": "application/vnd.docker.distribution.manifest.v2+json", "digest": "sha256:fff", "size": 528,
     "platform": {"architecture": "arm64", "os": "linux", "variant": "v8"}}
  ]
}`
	singleDockerManifest = `{
  "schemaVersion": 2,
  "mediaType": "application/vnd.docker.distribution.manifest.v2+json",
  "config": {"mediaType": "application/vnd.docker.container.image.v1+json", "digest": "sha256:111", "size": 1470},
  "layers": [{"mediaType": "application/vnd.docker.image.rootfs.diff.tar.gzip", "digest": "sha256:222", "size": 2000}]
}`
	singleOCIManifest = `{
  "schemaVersion": 2,
  "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:333", "size": 1470},
  "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": "sha256:444", "size": 2000}]
}`
	// An OCI index may leave mediaType out of the document.
	indexNoMediaType = `{
  "schemaVersion": 2,
  "manifests": [
    {"mediaType": "application/vnd.oci.image.manifest.v1+json", "digest": "sha256:555", "size": 1033,
     "platform": {"architecture": "arm64", "os": "linux"}}
  ]
}`
)

func TestImageManifestPlatforms(t *testing.T) {
	tests := []struct {
		name      string
		mediaType string
		body      string
		want      []string // nil: platform unknown (single manifest)
	}{
		{"OCI index with arm64 and attestation", MediaTypeOCIIndex, indexArm64WithAttestation, []string{"linux/arm64"}},
		{"OCI index with amd64 and attestation", MediaTypeOCIIndex, indexAmd64WithAttestation, []string{"linux/amd64"}},
		{"OCI index with only an attestation", MediaTypeOCIIndex, indexAttestationOnly, []string{}},
		{"Docker manifest list, variant dropped", MediaTypeDockerManifestList, dockerManifestList, []string{"linux/amd64", "linux/arm64"}},
		{"media type from the document", "", indexArm64WithAttestation, []string{"linux/arm64"}},
		{"OCI index with no media type anywhere", "", indexNoMediaType, []string{"linux/arm64"}},
		{"single Docker v2 manifest", MediaTypeDockerManifest, singleDockerManifest, nil},
		{"single OCI manifest", MediaTypeOCIManifest, singleOCIManifest, nil},
		{"single OCI manifest with no media type", "", singleOCIManifest, nil},
		{"unknown media type", "application/vnd.docker.distribution.manifest.v1+json", `{"schemaVersion": 1}`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ImageManifest{MediaType: tt.mediaType, Body: tt.body}.Platforms()
			if err != nil {
				t.Fatalf("Platforms: %v", err)
			}
			if (got == nil) != (tt.want == nil) || !slices.Equal(got, tt.want) {
				t.Errorf("Platforms() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestImageManifestPlatforms_invalidJSON(t *testing.T) {
	if _, err := (ImageManifest{MediaType: MediaTypeOCIIndex, Body: "not json"}).Platforms(); err == nil {
		t.Fatal("expected an error for a manifest that is not JSON")
	}
}

func TestImageManifest_found(t *testing.T) {
	var in *ecr.BatchGetImageInput
	c := &ECRClient{client: &mockECR{
		batchGetImageFn: func(_ context.Context, got *ecr.BatchGetImageInput, _ ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
			in = got
			return &ecr.BatchGetImageOutput{Images: []types.Image{{
				ImageManifest:          aws.String(indexArm64WithAttestation),
				ImageManifestMediaType: aws.String(MediaTypeOCIIndex),
			}}}, nil
		},
	}, accountID: "123", region: "us-east-1"}

	m, found, err := c.ImageManifest(context.Background(), "burst-workers-go", "abc-amd64")
	if err != nil {
		t.Fatalf("ImageManifest: %v", err)
	}
	if !found {
		t.Fatal("expected the image to be found")
	}
	if m.MediaType != MediaTypeOCIIndex || m.Body != indexArm64WithAttestation {
		t.Errorf("ImageManifest = %+v", m)
	}

	if got := aws.ToString(in.RepositoryName); got != "burst-workers-go" {
		t.Errorf("RepositoryName = %q", got)
	}
	if len(in.ImageIds) != 1 || aws.ToString(in.ImageIds[0].ImageTag) != "abc-amd64" {
		t.Errorf("ImageIds = %+v, want the one tag", in.ImageIds)
	}
	// Without the index and list types ECR would not return a multi-platform
	// image's index.
	for _, mt := range []string{MediaTypeOCIIndex, MediaTypeDockerManifestList, MediaTypeOCIManifest, MediaTypeDockerManifest} {
		if !slices.Contains(in.AcceptedMediaTypes, mt) {
			t.Errorf("AcceptedMediaTypes %v is missing %s", in.AcceptedMediaTypes, mt)
		}
	}
}

func TestImageManifest_notFound(t *testing.T) {
	tests := []struct {
		name string
		out  *ecr.BatchGetImageOutput
		err  error
	}{
		{"tag not found", &ecr.BatchGetImageOutput{Failures: []types.ImageFailure{{
			FailureCode:   types.ImageFailureCodeImageNotFound,
			FailureReason: aws.String("Requested image not found"),
		}}}, nil},
		{"repository not found", nil, &types.RepositoryNotFoundException{}},
		{"empty response", &ecr.BatchGetImageOutput{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &ECRClient{client: &mockECR{
				batchGetImageFn: func(_ context.Context, _ *ecr.BatchGetImageInput, _ ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
					return tt.out, tt.err
				},
			}, accountID: "123", region: "us-east-1"}
			_, found, err := c.ImageManifest(context.Background(), "burst-workers-go", "abc-amd64")
			if err != nil {
				t.Fatalf("ImageManifest: %v", err)
			}
			if found {
				t.Error("expected the image not to be found")
			}
		})
	}
}

func TestImageManifest_errors(t *testing.T) {
	boom := errors.New("AccessDeniedException")
	tests := []struct {
		name    string
		out     *ecr.BatchGetImageOutput
		err     error
		wantErr string
	}{
		{"API error", nil, boom, "AccessDeniedException"},
		{"other failure", &ecr.BatchGetImageOutput{Failures: []types.ImageFailure{{
			FailureCode:   types.ImageFailureCodeKmsError,
			FailureReason: aws.String("key disabled"),
		}}}, nil, "KmsError: key disabled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &ECRClient{client: &mockECR{
				batchGetImageFn: func(_ context.Context, _ *ecr.BatchGetImageInput, _ ...func(*ecr.Options)) (*ecr.BatchGetImageOutput, error) {
					return tt.out, tt.err
				},
			}, accountID: "123", region: "us-east-1"}
			_, found, err := c.ImageManifest(context.Background(), "burst-workers-go", "abc-amd64")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("ImageManifest error = %v, want one containing %q", err, tt.wantErr)
			}
			if tt.err != nil && !errors.Is(err, tt.err) {
				t.Errorf("error %v does not wrap the API error", err)
			}
			if found {
				t.Error("found must be false on error")
			}
		})
	}
}
