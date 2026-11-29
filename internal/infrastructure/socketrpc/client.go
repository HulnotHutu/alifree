// Package socketrpc implements the cli side's RPC transport to the daemon
// over its unix socket. When the daemon is not running, Ask/Fetch return a
// concise error with the start hint — the cli deliberately never spawns a
// daemon itself: a detached process would live outside systemd's
// management (see docs/aihelpme.md).
package socketrpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/HulnotHutu/dashscope-call/internal/config"
	"github.com/HulnotHutu/dashscope-call/internal/domain/job"
)

// Client talks to the daemon over its unix socket.
type Client struct {
	http *http.Client // short requests (put/wait/get), with an overall timeout
	raw  *http.Client // stream reads: no overall timeout, the generation
	// itself decides how long
}

// NewClient returns a client for SocketPath.
func NewClient() *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return net.Dial("unix", config.SocketPath())
		},
	}
	return &Client{
		http: &http.Client{Timeout: 10 * time.Second, Transport: tr},
		raw:  &http.Client{Transport: tr},
	}
}

// askWait is how long the cli blocks on a fresh question before giving up
// and leaving the answer for a later bare invocation.
const askWait = 5 * time.Second

// Ask submits one question and returns its outcome. In blocking mode (the
// daemon default) it waits up to askWait: short questions finish inside
// that window and come back immediately, longer ones return res == nil and
// keep processing daemon-side — a later Fetch returns them. In stream mode
// every delta is forwarded to onDelta as it arrives and the returned result
// carries the full answer. When the daemon is not running the error says so
// with the start hint (see ConnHint).
func Ask(question string, onDelta func(string)) (*job.Job, error) {
	c := NewClient()
	id, stream, err := c.Put(question)
	if err != nil {
		return nil, ConnHint(err)
	}
	if stream {
		return c.Stream(id, onDelta)
	}
	return c.Wait(id)
}

// resultResp is the JSON shape shared by the /wait and /get replies.
type resultResp struct {
	State  string `json:"state"`
	ID     string `json:"id"`
	Answer string `json:"answer"`
	Err    string `json:"error"`
}

// RespErr turns a non-200 daemon response into a compact error carrying the
// truncated body.
func RespErr(resp *http.Response) error {
	b, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("HTTP %d：%s", resp.StatusCode, truncate(string(b), 200))
}

// connError reports that the daemon is not reachable. Its message stays
// concise — what happened and how to start the daemon — while the raw
// transport cause remains reachable through Unwrap for the cli's verbose
// (-v) output.
type connError struct {
	cause error
}

func (e *connError) Error() string {
	return "aihelpmed 未运行；启动：systemctl --user start aihelpmed，或直接运行 aihelpmed"
}

func (e *connError) Unwrap() error { return e.cause }

// ConnHint turns connection-level failures (nothing listening on the
// socket) into a concise connError. Non-connection failures (HTTP status,
// decode) pass through unchanged.
func ConnHint(err error) error {
	var oe *net.OpError
	if errors.As(err, &oe) {
		return &connError{cause: err}
	}
	return err
}

// Wait blocks up to askWait for the given job's result, or returns nil when
// it is not ready in time (state "pending").
func (c *Client) Wait(id string) (*job.Job, error) {
	q := url.Values{"id": {id}, "timeout": {askWait.String()}}.Encode()
	resp, err := c.http.Get("http://aihelpme/wait?" + q)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out resultResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.State != "ready" {
		return nil, nil
	}
	return &job.Job{ID: out.ID, Answer: out.Answer, Err: out.Err}, nil
}

// Fetch returns the newest finished result from the daemon, or nil when
// nothing is ready yet (still processing, or no job at all). When the
// daemon is not running the error says so with the start hint (see Ask).
func Fetch() (*job.Job, error) {
	c := NewClient()
	res, err := c.Get()
	if err != nil {
		return nil, ConnHint(err)
	}
	return res, nil
}

// Put sends one question to the daemon and returns its job id plus whether
// the job will stream.
func (c *Client) Put(question string) (string, bool, error) {
	body, err := json.Marshal(map[string]string{"question": question})
	if err != nil {
		return "", false, err
	}
	resp, err := c.http.Post("http://aihelpme/put", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false, RespErr(resp)
	}
	var out struct {
		ID     string `json:"id"`
		Stream bool   `json:"stream"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", false, err
	}
	return out.ID, out.Stream, nil
}

// Get returns the newest finished result, or nil when the daemon has
// nothing ready yet (state "pending").
func (c *Client) Get() (*job.Job, error) {
	resp, err := c.http.Get("http://aihelpme/get")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out resultResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if out.State != "ready" {
		return nil, nil
	}
	return &job.Job{ID: out.ID, Answer: out.Answer, Err: out.Err}, nil
}

// Stream follows the job's generation over the /stream SSE endpoint,
// forwarding each delta to onDelta, and returns the finished result. It
// uses the raw client: a long generation must not hit the short-request
// timeout.
func (c *Client) Stream(id string, onDelta func(string)) (*job.Job, error) {
	resp, err := c.raw.Get("http://aihelpme/stream?id=" + url.QueryEscape(id))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, RespErr(resp)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev struct {
			T      string `json:"t"`
			Done   bool   `json:"done"`
			Answer string `json:"answer"`
			Err    string `json:"error"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev) != nil {
			continue
		}
		if ev.T != "" && onDelta != nil {
			onDelta(ev.T)
		}
		if ev.Done {
			return &job.Job{ID: id, Answer: ev.Answer, Err: ev.Err}, nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("流式连接提前结束")
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
