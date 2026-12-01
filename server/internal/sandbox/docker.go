package sandbox

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"rea-anything/server/internal/profile"
)

const (
	apiPrefix        = "/v1.43"
	runnerUser       = "10001:10001"
	tmpfsScratch     = "rw,noexec,nosuid,nodev,size=1g"
	tmpfsHome        = "rw,noexec,nosuid,nodev,size=256m,uid=10001,gid=10001"
	tmpfsOutput      = "rw,noexec,nosuid,nodev,size=64m,uid=10001,gid=10001"
	cleanupTimeout   = 30 * time.Second
	maxErrorBody     = 4 << 10
	maxInspectBody   = 4 << 20
	maxDiagnostics   = 64 << 10
	streamStdout     = 1
	streamStderr     = 2
	frameHeaderBytes = 8
	nanoCPUsPerCPU   = 1_000_000_000
)

var ErrNotStarted = errors.New("the sandbox was never started")

var ErrSampleTransfer = errors.New("the sample did not reach the sandbox in time")

var containerID = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

type Spec struct {
	Name         string
	Image        string
	Command      []string
	Env          []string
	SamplePath   string
	SampleTarget string
	WorkingDir   string
	Scratch      string
	Network      string
	Runtime      string
	MemoryBytes  int64
	CPUs         float64
	PIDs         int64
	Labels       map[string]string
	Remote       *Remote
}

type Remote struct {
	Job         string
	Upload      string
	Intent      profile.Intent
	LocalSample string
	SHA256      string
	Bytes       int64
	Analysis    time.Duration
	Expires     time.Time
	RunsOn      func(executor string)
	Progress    func(fetched int64, started bool)
}

type Docker struct {
	client *http.Client
	base   string
}

type Exit struct {
	Code        int
	OutOfMemory bool
	TimedOut    bool
	Diagnostics string
}

func NewDocker(socketPath string) *Docker {
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
	}
	return &Docker{client: &http.Client{Transport: transport}, base: "http://docker"}
}

func NewDockerHost(host string) (*Docker, error) {
	switch {
	case strings.HasPrefix(host, "unix://"):
		return NewDocker(strings.TrimPrefix(host, "unix://")), nil
	case strings.HasPrefix(host, "tcp://"):
		return &Docker{client: &http.Client{}, base: "http://" + strings.TrimPrefix(host, "tcp://")}, nil
	}
	return nil, fmt.Errorf("docker host %q must start with unix:// or tcp://", host)
}

func NewDockerAt(base string, client *http.Client) *Docker {
	return &Docker{client: client, base: base}
}

func (s Spec) validate() error {
	switch {
	case s.Name == "" || s.Image == "" || len(s.Command) == 0:
		return errors.New("sandbox spec needs a name, an image and a command")
	case s.SamplePath == "" || s.SampleTarget == "":
		return errors.New("sandbox spec needs a sample path and target")
	case s.MemoryBytes <= 0 || s.CPUs <= 0 || s.PIDs <= 0:
		return errors.New("sandbox spec needs positive memory, cpu and pid limits")
	case s.Network == "":
		return errors.New("sandbox spec needs an explicit network")
	}
	return nil
}

func (s Spec) createBody() map[string]any {
	return map[string]any{
		"Image":           s.Image,
		"User":            runnerUser,
		"Entrypoint":      s.Command[:1],
		"Cmd":             s.Command[1:],
		"Env":             s.Env,
		"WorkingDir":      s.WorkingDir,
		"Labels":          s.Labels,
		"AttachStdin":     false,
		"OpenStdin":       false,
		"Tty":             false,
		"NetworkDisabled": s.Network == "none",
		"HostConfig": map[string]any{
			"ReadonlyRootfs": true,
			"CapDrop":        []string{"ALL"},
			"SecurityOpt":    []string{"no-new-privileges"},
			"Init":           true,
			"Privileged":     false,
			"NetworkMode":    s.Network,
			"Runtime":        s.Runtime,
			"Memory":         s.MemoryBytes,
			"MemorySwap":     s.MemoryBytes,
			"NanoCpus":       int64(s.CPUs * nanoCPUsPerCPU),
			"PidsLimit":      s.PIDs,
			"Binds":          []string{s.SamplePath + ":" + s.SampleTarget + ":ro"},
			"Mounts":         scratchMounts(s.Scratch),
			"Tmpfs":          map[string]string{"/tmp": tmpfsScratch, "/home/runner": tmpfsHome, "/out": tmpfsOutput},
			"AutoRemove":     false,
			"RestartPolicy":  map[string]string{"Name": "no"},
		},
	}
}

func scratchMounts(target string) []map[string]any {
	if target == "" {
		return []map[string]any{}
	}
	return []map[string]any{{"Type": "volume", "Target": target, "VolumeOptions": map[string]any{"NoCopy": false}}}
}

func (d *Docker) call(ctx context.Context, method, path string, query url.Values, body any) (*http.Response, error) {
	var payload io.Reader = http.NoBody
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode docker request: %w", err)
		}
		payload = bytes.NewReader(encoded)
	}
	target := d.base + apiPrefix + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, fmt.Errorf("build docker request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker %s %s: %w", method, path, err)
	}
	return resp, nil
}

func drain(resp *http.Response) (string, error) {
	text, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return string(bytes.TrimSpace(text)), errors.Join(readErr, resp.Body.Close())
}

func (d *Docker) expect(ctx context.Context, method, path string, query url.Values, body any, accepted ...int) error {
	resp, err := d.call(ctx, method, path, query, body)
	if err != nil {
		return err
	}
	text, err := drain(resp)
	if err != nil {
		return fmt.Errorf("docker %s %s: %w", method, path, err)
	}
	for _, status := range accepted {
		if resp.StatusCode == status {
			return nil
		}
	}
	return fmt.Errorf("docker %s %s: status %d: %s", method, path, resp.StatusCode, text)
}

func (d *Docker) create(ctx context.Context, spec Spec) (string, error) {
	resp, err := d.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {spec.Name}}, spec.createBody())
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusCreated {
		text, drainErr := drain(resp)
		return "", errors.Join(fmt.Errorf("create container: status %d: %s", resp.StatusCode, text), drainErr)
	}
	var created struct {
		ID string `json:"Id"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBody)).Decode(&created)
	if err := errors.Join(decodeErr, resp.Body.Close()); err != nil {
		return "", fmt.Errorf("create container: %w", err)
	}
	if created.ID == "" {
		return "", errors.New("create container: empty id")
	}
	return created.ID, nil
}

func (d *Docker) remove(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	return d.expect(ctx, http.MethodDelete, "/containers/"+id, url.Values{"force": {"1"}, "v": {"1"}}, nil, http.StatusNoContent, http.StatusNotFound)
}

func (d *Docker) kill(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	return d.expect(ctx, http.MethodPost, "/containers/"+id+"/kill", nil, nil, http.StatusNoContent, http.StatusConflict, http.StatusNotFound)
}

func (d *Docker) wait(id string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	resp, err := d.call(ctx, http.MethodPost, "/containers/"+id+"/wait", nil, nil)
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		text, drainErr := drain(resp)
		return 0, errors.Join(fmt.Errorf("wait for container: status %d: %s", resp.StatusCode, text), drainErr)
	}
	var result struct {
		StatusCode int `json:"StatusCode"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBody)).Decode(&result)
	if err := errors.Join(decodeErr, resp.Body.Close()); err != nil {
		return 0, fmt.Errorf("wait for container: %w", err)
	}
	return result.StatusCode, nil
}

func (d *Docker) outOfMemory(id string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	resp, err := d.call(ctx, http.MethodGet, "/containers/"+id+"/json", nil, nil)
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusOK {
		text, drainErr := drain(resp)
		return false, errors.Join(fmt.Errorf("inspect container: status %d: %s", resp.StatusCode, text), drainErr)
	}
	var result struct {
		State struct {
			OOMKilled bool `json:"OOMKilled"`
		} `json:"State"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxInspectBody)).Decode(&result)
	if err := errors.Join(decodeErr, resp.Body.Close()); err != nil {
		return false, fmt.Errorf("inspect container: %w", err)
	}
	return result.State.OOMKilled, nil
}

type cappedBuffer struct {
	data []byte
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.data = append(c.data, p...)
	if excess := len(c.data) - maxDiagnostics; excess > 0 {
		c.data = append(c.data[:0], c.data[excess:]...)
	}
	return len(p), nil
}

func demux(stream io.Reader, stdout, stderr io.Writer) error {
	header := make([]byte, frameHeaderBytes)
	for {
		if _, err := io.ReadFull(stream, header); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read log frame: %w", err)
		}
		size := int64(binary.BigEndian.Uint32(header[4:]))
		var target io.Writer
		switch header[0] {
		case streamStdout:
			target = stdout
		case streamStderr:
			target = stderr
		default:
			target = io.Discard
		}
		if _, err := io.CopyN(target, stream, size); err != nil {
			return fmt.Errorf("read log payload: %w", err)
		}
	}
}

func (d *Docker) Run(ctx context.Context, spec Spec, handle func(stdout io.Reader)) (exit Exit, err error) {
	if err := spec.validate(); err != nil {
		return Exit{}, err
	}
	id, err := d.create(ctx, spec)
	if err != nil {
		return Exit{}, err
	}
	defer func() { err = errors.Join(err, d.remove(id)) }()
	if err := d.expect(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, http.StatusNoContent); err != nil {
		return Exit{}, err
	}
	logs, err := d.call(ctx, http.MethodGet, "/containers/"+id+"/logs", url.Values{"follow": {"1"}, "stdout": {"1"}, "stderr": {"1"}}, nil)
	if err != nil {
		return Exit{}, errors.Join(err, d.kill(id))
	}
	if logs.StatusCode != http.StatusOK {
		text, drainErr := drain(logs)
		return Exit{}, errors.Join(fmt.Errorf("follow logs: status %d: %s", logs.StatusCode, text), drainErr, d.kill(id))
	}
	body := logs.Body
	defer func() { err = errors.Join(err, body.Close()) }()
	reader, writer := io.Pipe()
	diagnostics := &cappedBuffer{}
	streamed := make(chan struct{})
	go func() {
		writer.CloseWithError(demux(body, writer, diagnostics))
		close(streamed)
	}()
	handle(reader)
	closeErr := errors.Join(reader.Close(), body.Close())
	<-streamed
	killErr := d.kill(id)
	code, waitErr := d.wait(id)
	oom, inspectErr := d.outOfMemory(id)
	return Exit{Code: code, OutOfMemory: oom, Diagnostics: string(diagnostics.data)}, errors.Join(closeErr, killErr, waitErr, inspectErr)
}

type Leftover struct {
	ID     string
	Labels map[string]string
}

func (d *Docker) Labeled(ctx context.Context, key, value string) ([]Leftover, error) {
	filters, err := json.Marshal(map[string][]string{"label": {key + "=" + value}})
	if err != nil {
		return nil, fmt.Errorf("encode container filter: %w", err)
	}
	resp, err := d.call(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		text, drainErr := drain(resp)
		return nil, errors.Join(fmt.Errorf("list containers: status %d: %s", resp.StatusCode, text), drainErr)
	}
	var listed []struct {
		ID     string            `json:"Id"`
		Labels map[string]string `json:"Labels"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxInspectBody)).Decode(&listed)
	if err := errors.Join(decodeErr, resp.Body.Close()); err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	found := make([]Leftover, 0, len(listed))
	for _, item := range listed {
		if containerID.MatchString(item.ID) && item.Labels[key] == value {
			found = append(found, Leftover{ID: item.ID, Labels: item.Labels})
		}
	}
	return found, nil
}

func (d *Docker) ImageLabel(ctx context.Context, image, key string) (string, error) {
	resp, err := d.call(ctx, http.MethodGet, "/images/"+url.PathEscape(image)+"/json", nil, nil)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		text, drainErr := drain(resp)
		return "", errors.Join(fmt.Errorf("inspect image %s: status %d: %s", image, resp.StatusCode, text), drainErr)
	}
	var inspected struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, maxInspectBody)).Decode(&inspected)
	if err := errors.Join(decodeErr, resp.Body.Close()); err != nil {
		return "", fmt.Errorf("inspect image %s: %w", image, err)
	}
	return inspected.Config.Labels[key], nil
}

const KeyVariable = "DEEPSEEK_API_KEY"

func RunnerEnvironment(key, proxy string) []string {
	env := []string{KeyVariable + "=" + key}
	if proxy != "" {
		env = append(env, "HTTPS_PROXY="+proxy, "HTTP_PROXY="+proxy, "NODE_USE_ENV_PROXY=1")
	}
	return env
}

func (d *Docker) Remove(id string) error {
	return d.remove(id)
}
