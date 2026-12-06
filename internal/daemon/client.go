package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"

	"github.com/monochromegane/jarvis/internal/task"
)

type Client struct{ http *http.Client }

func NewClient(home string) *Client {
	sock := SocketPath(home)
	return &Client{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
	}}}
}

func (c *Client) NewTask(ctx context.Context, req NewTaskRequest) (task.Task, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return task.Task{}, err
	}
	var t task.Task
	return t, c.do(ctx, http.MethodPost, "/tasks", body, &t)
}

func (c *Client) NewWorkspace(ctx context.Context, req NewWorkspaceRequest) (task.Workspace, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return task.Workspace{}, err
	}
	var ws task.Workspace
	return ws, c.do(ctx, http.MethodPost, "/workspaces", body, &ws)
}

func (c *Client) NewAgent(ctx context.Context, req NewAgentRequest) (task.Agent, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return task.Agent{}, err
	}
	var a task.Agent
	return a, c.do(ctx, http.MethodPost, "/agents", body, &a)
}

func (c *Client) Send(ctx context.Context, req SendRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	var a task.Agent
	return c.do(ctx, http.MethodPost, "/messages", body, &a)
}

func (c *Client) Clean(ctx context.Context, req CleanRequest) ([]CleanResult, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var rs []CleanResult
	return rs, c.do(ctx, http.MethodPost, "/tasks/clean", body, &rs)
}

func (c *Client) List(ctx context.Context) ([]task.Task, error) {
	var ts []task.Task
	return ts, c.do(ctx, http.MethodGet, "/tasks", nil, &ts)
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://jarvisd"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("reach jarvisd (is `jarvis daemon` running?): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("jarvisd: %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
