package aji

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	internalaws "github.com/scttfrdmn/burst-core/internal/aws"
	internalconfig "github.com/scttfrdmn/burst-core/internal/config"
	"github.com/scttfrdmn/burst-core/pkg/protocol"
)

const fakeECRBaseURI = "123456789012.dkr.ecr.us-east-1.amazonaws.com"

// awsCall is one request to fakeAWS.
type awsCall struct {
	op   string // e.g. "ecr:BatchGetImage", "s3:PutObject", "ec2:DescribeVpcs"
	key  string // object key, for s3:PutObject
	body []byte
}

// fakeAWS is a loopback stand-in for the AWS APIs Submit calls: ECR
// BatchGetImage, S3 PutObject, EC2 DescribeVpcs, DescribeSubnets and
// DescribeSecurityGroups, and ECS RegisterTaskDefinition and RunTask. It
// records every request in order. Submit builds its AWS clients itself, so
// the in-memory fakes used elsewhere cannot be injected; the SDK reaches this
// server through AWS_ENDPOINT_URL instead.
type fakeAWS struct {
	t     *testing.T
	image *internalaws.ImageManifest // what BatchGetImage returns; nil: not found

	mu    sync.Mutex
	calls []awsCall
}

func (f *fakeAWS) record(c awsCall) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
}

func (f *fakeAWS) recorded() []awsCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]awsCall(nil), f.calls...)
}

func (f *fakeAWS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		f.t.Errorf("fakeAWS: reading body: %v", err)
	}
	target := r.Header.Get("X-Amz-Target")
	switch {
	case strings.HasPrefix(target, "AmazonEC2ContainerRegistry_V20150921."):
		op := "ecr:" + strings.TrimPrefix(target, "AmazonEC2ContainerRegistry_V20150921.")
		f.record(awsCall{op: op, body: body})
		if op != "ecr:BatchGetImage" {
			break
		}
		if f.image == nil {
			writeAWSJSON(w, http.StatusOK, `{"images":[],"failures":[{"failureCode":"ImageNotFound","failureReason":"Requested image not found"}]}`)
			return
		}
		out, err := json.Marshal(map[string]any{
			"images": []map[string]string{{
				"imageManifest":          f.image.Body,
				"imageManifestMediaType": f.image.MediaType,
			}},
			"failures": []any{},
		})
		if err != nil {
			f.t.Errorf("fakeAWS: %v", err)
		}
		writeAWSJSON(w, http.StatusOK, string(out))
		return
	case strings.HasPrefix(target, "AmazonEC2ContainerServiceV20141113."):
		op := "ecs:" + strings.TrimPrefix(target, "AmazonEC2ContainerServiceV20141113.")
		f.record(awsCall{op: op, body: body})
		switch op {
		case "ecs:RegisterTaskDefinition":
			writeAWSJSON(w, http.StatusOK, `{"taskDefinition":{"taskDefinitionArn":"arn:aws:ecs:us-east-1:123456789012:task-definition/burst-x:1"}}`)
			return
		case "ecs:RunTask":
			writeAWSJSON(w, http.StatusOK, `{"tasks":[{"taskArn":"arn:aws:ecs:us-east-1:123456789012:task/burst-cluster/abc"}],"failures":[]}`)
			return
		}
	case r.Method == http.MethodPut:
		// Path-style S3: /{bucket}/{key}
		_, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		f.record(awsCall{op: "s3:PutObject", key: key, body: body})
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusOK)
		return
	case r.Method == http.MethodPost && target == "":
		form, _ := url.ParseQuery(string(body))
		action := form.Get("Action")
		f.record(awsCall{op: "ec2:" + action, body: body})
		if resp, ok := ec2Responses[action]; ok {
			w.Header().Set("Content-Type", "text/xml")
			fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><%[1]sResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>r</requestId>%[2]s</%[1]sResponse>`, action, resp)
			return
		}
	default:
		f.record(awsCall{op: r.Method + " " + r.URL.Path, body: body})
	}
	f.t.Errorf("fakeAWS: unexpected request %s %s (target %q)", r.Method, r.URL.Path, target)
	writeAWSJSON(w, http.StatusBadRequest, `{"__type":"ValidationException","message":"not faked"}`)
}

var ec2Responses = map[string]string{
	"DescribeVpcs":           `<vpcSet><item><vpcId>vpc-1</vpcId><isDefault>true</isDefault></item></vpcSet>`,
	"DescribeSubnets":        `<subnetSet><item><subnetId>subnet-1</subnetId></item></subnetSet>`,
	"DescribeSecurityGroups": `<securityGroupInfo><item><groupId>sg-1</groupId><groupName>default</groupName></item></securityGroupInfo>`,
}

func writeAWSJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// fakeAWSSession points the burst config and the AWS SDK at a temporary HOME
// and at fake, and returns Session(opts...).
func fakeAWSSession(t *testing.T, fake *fakeAWS, opts ...Option) *DetachedSession {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(home, "aws-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(home, "aws-credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	cfg := &internalconfig.Config{
		Region:           "us-east-1",
		S3Bucket:         "burst-test",
		ECSCluster:       "burst-cluster",
		ECRBaseURI:       fakeECRBaseURI,
		ExecutionRoleARN: "arn:aws:iam::123456789012:role/burst-execution-role",
		TaskRoleARN:      "arn:aws:iam::123456789012:role/burst-task-role",
		DefaultCPU:       1,
		DefaultMemoryGB:  2,
		DefaultWorkers:   2,
	}
	if err := cfg.Save(); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	s, err := Session(context.Background(), opts...)
	if err != nil {
		t.Fatalf("Session: %v", err)
	}
	return s
}

func submitTestDouble(x int) (int, error) { return 2 * x, nil }

func init() { Register("submitTestDouble", submitTestDouble) }

// imageLookupTag returns the repository and tag of a BatchGetImage request.
func imageLookupTag(t *testing.T, c awsCall) (repo, tag string) {
	t.Helper()
	var in struct {
		RepositoryName string `json:"repositoryName"`
		ImageIDs       []struct {
			ImageTag string `json:"imageTag"`
		} `json:"imageIds"`
	}
	if err := json.Unmarshal(c.body, &in); err != nil || len(in.ImageIDs) != 1 {
		t.Fatalf("BatchGetImage body %s: %v", c.body, err)
	}
	return in.RepositoryName, in.ImageIDs[0].ImageTag
}

// TestSubmit_unusableImageWritesNothing: Submit checks the arch-suffixed tag
// that Setup pushes, and when the image is missing, or is there but not
// built for the task's platform, it returns BurstSetupError without writing a
// manifest or uploading tasks.
func TestSubmit_unusableImageWritesNothing(t *testing.T) {
	tests := []struct {
		name            string
		image           *internalaws.ImageManifest
		wantRemediation string
	}{
		{"missing", nil, "run aji.Setup() before submitting work"},
		// An arm64 tag holding an amd64-only index: ECS could not pull it.
		{"wrong platform", ptr(ociIndex("linux/amd64")), "run aji.Setup() again to rebuild it for linux/arm64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := writeBinary(t, "worker", "linux worker binary")
			fake := &fakeAWS{t: t, image: tt.image}
			s := fakeAWSSession(t, fake, WithArch("arm64"), WithWorkerBinaryPath(bin))

			_, err := Submit(context.Background(), s, []int{1, 2, 3, 4}, submitTestDouble)
			var se *BurstSetupError
			if !errors.As(err, &se) {
				t.Fatalf("expected BurstSetupError, got %T: %v", err, err)
			}
			if se.Remediation != tt.wantRemediation {
				t.Errorf("Remediation = %q, want %q", se.Remediation, tt.wantRemediation)
			}

			calls := fake.recorded()
			if len(calls) != 1 || calls[0].op != "ecr:BatchGetImage" {
				var ops []string
				for _, c := range calls {
					ops = append(ops, c.op+" "+c.key)
				}
				t.Fatalf("AWS calls = %q, want only ecr:BatchGetImage", ops)
			}
			repo, tag := imageLookupTag(t, calls[0])
			if want := mustEnvHash(t, bin) + "-arm64"; repo != workerRepo || tag != want {
				t.Errorf("Submit looked up %s:%s, want %s:%s", repo, tag, workerRepo, want)
			}
		})
	}
}

// TestSubmit_launchesSetupImage: Submit verifies the image Setup pushed for
// WithWorkerBinaryPath and WithArch before its first S3 write, and registers
// the task definition with that image and architecture.
func TestSubmit_launchesSetupImage(t *testing.T) {
	bin := writeBinary(t, "worker", "linux worker binary")
	wantTag := mustEnvHash(t, bin) + "-arm64"
	fake := &fakeAWS{t: t, image: ptr(ociIndex("linux/arm64"))}
	s := fakeAWSSession(t, fake, WithWorkers(2), WithArch("arm64"), WithWorkerBinaryPath(bin))

	id, err := Submit(context.Background(), s, []int{1, 2, 3, 4}, submitTestDouble)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	calls := fake.recorded()
	var ops []string
	for _, c := range calls {
		ops = append(ops, c.op)
	}
	if len(calls) == 0 || calls[0].op != "ecr:BatchGetImage" {
		t.Fatalf("first AWS call is not the image check: %q", ops)
	}
	if repo, tag := imageLookupTag(t, calls[0]); repo != workerRepo || tag != wantTag {
		t.Errorf("Submit looked up %s:%s, want %s:%s", repo, tag, workerRepo, wantTag)
	}

	manifestKey := "sessions/" + id + "/manifest.json"
	var puts []string
	var registered, runs int
	for _, c := range calls {
		switch c.op {
		case "s3:PutObject":
			puts = append(puts, c.key)
			if c.key == manifestKey && len(puts) == 1 {
				var m protocol.Manifest
				if err := json.Unmarshal(c.body, &m); err != nil {
					t.Fatalf("manifest: %v", err)
				}
				if m.EnvHash != mustEnvHash(t, bin) {
					t.Errorf("manifest env hash = %q, want the hash of %s", m.EnvHash, bin)
				}
			}
		case "ecs:RegisterTaskDefinition":
			registered++
			var in struct {
				RuntimePlatform struct {
					CPUArchitecture string `json:"cpuArchitecture"`
				} `json:"runtimePlatform"`
				ContainerDefinitions []struct {
					Image string `json:"image"`
				} `json:"containerDefinitions"`
			}
			if err := json.Unmarshal(c.body, &in); err != nil || len(in.ContainerDefinitions) != 1 {
				t.Fatalf("RegisterTaskDefinition body %s: %v", c.body, err)
			}
			if got := in.RuntimePlatform.CPUArchitecture; got != "ARM64" {
				t.Errorf("task definition CPU architecture = %q, want ARM64", got)
			}
			if got, want := in.ContainerDefinitions[0].Image, fakeECRBaseURI+"/burst-workers-go:"+wantTag; got != want {
				t.Errorf("task definition image = %q, want %q", got, want)
			}
		case "ecs:RunTask":
			runs++
		}
	}
	if len(puts) == 0 || puts[0] != manifestKey {
		t.Errorf("first S3 write = %q, want the manifest %s", puts, manifestKey)
	}
	if registered != 1 || runs != 2 {
		t.Errorf("registered %d task definitions and ran %d tasks, want 1 and 2 (calls %q)", registered, runs, ops)
	}
	if s.imageURI != fakeECRBaseURI+"/burst-workers-go:"+wantTag {
		t.Errorf("session image URI = %q", s.imageURI)
	}
}
