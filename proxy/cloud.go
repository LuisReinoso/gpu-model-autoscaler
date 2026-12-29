package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type Instance struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// CloudProvider launches and terminates GPU instances.
type CloudProvider interface {
	Launch(ctx context.Context) (Instance, error)
	// Address returns the base URL of an instance, or "" while it has none.
	Address(ctx context.Context, id string) (string, error)
	// Terminate succeeds if the instance is already gone.
	Terminate(ctx context.Context, id string) error
}

func NewProvider(name string) (CloudProvider, error) {
	client := &http.Client{Timeout: 30 * time.Second}
	model := getEnv("MODEL_NAME", "Qwen/Qwen2.5-1.5B-Instruct")
	image := getEnv("WORKER_IMAGE", "vllm/vllm-openai:latest")
	switch name {
	case "", "stub":
		return &StubProvider{url: getEnv("STUB_WORKER_URL", "http://vllm-worker:8000")}, nil
	case "runpod":
		key := getEnv("RUNPOD_API_KEY", "")
		if key == "" {
			return nil, errors.New("RUNPOD_API_KEY is not set")
		}
		return &RunpodProvider{
			api:     apiClient{base: "https://api.runpod.io/v2", key: key, http: client},
			gpuType: getEnv("RUNPOD_GPU_TYPE", "NVIDIA RTX A4000"),
			image:   image, model: model,
		}, nil
	case "lambda":
		key, ssh := getEnv("LAMBDA_API_KEY", ""), getEnv("LAMBDA_SSH_KEY_NAME", "")
		if key == "" || ssh == "" {
			return nil, errors.New("LAMBDA_API_KEY and LAMBDA_SSH_KEY_NAME must be set")
		}
		return &LambdaProvider{
			api:          apiClient{base: "https://cloud.lambda.ai/api/v1", key: key, http: client},
			region:       getEnv("LAMBDA_REGION", "us-east-1"),
			instanceType: getEnv("LAMBDA_GPU_TYPE", "gpu_1x_a10"),
			sshKey:       ssh, image: image, model: model,
		}, nil
	}
	return nil, fmt.Errorf("unknown CLOUD_PROVIDER %q: use stub, runpod or lambda", name)
}

type apiError struct {
	Status int
	Body   string
}

func (e *apiError) Error() string { return fmt.Sprintf("api returned %d: %s", e.Status, e.Body) }

type apiClient struct {
	base string
	key  string
	http *http.Client
}

func (c apiClient) do(ctx context.Context, method, path string, in, out interface{}) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return &apiError{Status: resp.StatusCode, Body: strings.TrimSpace(string(raw))}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func ignoreNotFound(err error) error {
	var e *apiError
	if errors.As(err, &e) && e.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// RunpodProvider uses the Runpod REST API v2.
type RunpodProvider struct {
	api                   apiClient
	gpuType, image, model string
}

func (r *RunpodProvider) Launch(ctx context.Context) (Instance, error) {
	in := map[string]interface{}{
		"name":  workerName(),
		"image": r.image,
		"cmd":   []string{"--model", r.model},
		"disk":  50,
		"ports": []string{"8000/http"},
		"gpu":   map[string]interface{}{"id": r.gpuType, "count": 1},
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := r.api.do(ctx, http.MethodPost, "/pods", in, &out); err != nil {
		return Instance{}, fmt.Errorf("runpod launch: %w", err)
	}
	if out.ID == "" {
		return Instance{}, errors.New("runpod launch: response has no pod id")
	}
	addr, _ := r.Address(ctx, out.ID)
	return Instance{ID: out.ID, URL: addr}, nil
}

func (r *RunpodProvider) Address(_ context.Context, id string) (string, error) {
	return fmt.Sprintf("https://%s-8000.proxy.runpod.net", id), nil
}

func (r *RunpodProvider) Terminate(ctx context.Context, id string) error {
	return ignoreNotFound(r.api.do(ctx, http.MethodDelete, "/pods/"+url.PathEscape(id), nil, nil))
}

// LambdaProvider uses the Lambda Cloud API. The instances are plain virtual
// machines, so cloud-init starts the vLLM container on first boot.
type LambdaProvider struct {
	api                                        apiClient
	region, instanceType, sshKey, image, model string
}

func (l *LambdaProvider) Launch(ctx context.Context) (Instance, error) {
	in := map[string]interface{}{
		"region_name":        l.region,
		"instance_type_name": l.instanceType,
		"ssh_key_names":      []string{l.sshKey},
		"name":               workerName(),
		"user_data": fmt.Sprintf("#cloud-config\nruncmd:\n  - [docker, run, -d, --gpus, all, --ipc, host, -p, \"8000:8000\", %q, --model, %q]\n",
			l.image, l.model),
	}
	var out struct {
		Data struct {
			InstanceIDs []string `json:"instance_ids"`
		} `json:"data"`
	}
	if err := l.api.do(ctx, http.MethodPost, "/instance-operations/launch", in, &out); err != nil {
		return Instance{}, fmt.Errorf("lambda launch: %w", err)
	}
	if len(out.Data.InstanceIDs) == 0 {
		return Instance{}, errors.New("lambda launch: response has no instance id")
	}
	// The address is assigned later, while the instance boots.
	return Instance{ID: out.Data.InstanceIDs[0]}, nil
}

func (l *LambdaProvider) Address(ctx context.Context, id string) (string, error) {
	var out struct {
		Data struct {
			IP string `json:"ip"`
		} `json:"data"`
	}
	if err := l.api.do(ctx, http.MethodGet, "/instances/"+url.PathEscape(id), nil, &out); err != nil {
		return "", err
	}
	if out.Data.IP == "" {
		return "", nil
	}
	return "http://" + out.Data.IP + ":8000", nil
}

func (l *LambdaProvider) Terminate(ctx context.Context, id string) error {
	in := map[string]interface{}{"instance_ids": []string{id}}
	return ignoreNotFound(l.api.do(ctx, http.MethodPost, "/instance-operations/terminate", in, nil))
}

// StubProvider launches nothing. Its workers all point at the local stub
// worker, which lets the whole control loop run without a GPU or an account.
type StubProvider struct {
	url string
	mu  sync.Mutex
	n   int
}

func (s *StubProvider) Launch(context.Context) (Instance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return Instance{ID: fmt.Sprintf("stub-%d", s.n), URL: s.url}, nil
}

func (s *StubProvider) Address(context.Context, string) (string, error) { return s.url, nil }

func (s *StubProvider) Terminate(_ context.Context, id string) error {
	log.Printf("[stub] terminated %s", id)
	return nil
}

func workerName() string { return fmt.Sprintf("vllm-worker-%d", time.Now().UnixNano()) }
