package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The scheduler calls exactly one uploader for each admitted request. No
// automatic alternate engine or proxy fallback is permitted.
type uploadFunc func(api, path, hash string) (string, time.Duration, error)

type curlEngine struct {
	executable  string
	networkArgs []string
}

func newCurlEngine(opts NetworkOptions, api string) (*curlEngine, string, error) {
	executable, err := systemCurl()
	if err != nil {
		return nil, "", err
	}
	args, label, err := curlNetworkArgs(opts, api)
	if err != nil {
		return nil, "", err
	}
	return &curlEngine{executable: executable, networkArgs: args}, "cURL / " + label, nil
}

func curlNetworkArgs(opts NetworkOptions, api string) ([]string, string, error) {
	target, err := url.Parse(api)
	if err != nil {
		return nil, "", errors.New("Invalid upload endpoint")
	}
	var args []string
	label := "环境变量代理 / 系统路由（TUN）"
	switch opts.Mode {
	case "env", "":
	case "direct":
		args = append(args, "--proxy", "", "--noproxy", "*")
		label = "不使用 HTTP/SOCKS 代理（系统路由仍生效）"
	case "manual":
		p, err := checkedProxy(opts.Proxy)
		if err != nil {
			return nil, "", err
		}
		args = append(args, "--proxy", p.String(), "--noproxy", "")
		label = "手动代理 (" + p.Scheme + ")"
	case "system":
		cfg, err := readSystemProxy()
		if err != nil {
			return nil, "", err
		}
		p, applies, err := systemProxyFor(cfg, target)
		if err != nil {
			return nil, "", err
		}
		if applies {
			if p == nil {
				args = append(args, "--proxy", "", "--noproxy", "*")
				label = "Windows 代理排除 / 系统路由"
			} else {
				args = append(args, "--proxy", p.String(), "--noproxy", "")
				label = "Windows 手动系统代理"
			}
		} else if cfg.automatic {
			label += "（PAC/WPAD 未解析）"
		} else {
			label += "（无 Windows 手动代理）"
		}
	default:
		return nil, "", errors.New("未知网络模式")
	}
	if opts.Compatibility {
		args = append(args, "--http1.1")
		label += " / HTTP/1.1"
	}
	return args, label, nil
}

// Keep the Userhash off command lines, process environment, and disk. Curl's
// configuration is passed over an anonymous stdin pipe. Use form-string, not
// form, so an account string can never be interpreted as a local file path.
func curlQuoted(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
func curlHashConfig(hash string) (string, error) {
	if hash == "" || strings.IndexFunc(hash, unicode.IsControl) >= 0 {
		return "", errors.New("Userhash 含无效字符")
	}
	return "form-string = " + curlQuoted("userhash="+hash) + "\n", nil
}

// Bound memory even if a proxy or server produces an oversized response. The
// writer drains everything so it cannot block the child process.
type boundedOutput struct {
	buf          bytes.Buffer
	limit, total int
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	b.total += n
	if left := b.limit - b.buf.Len(); left > 0 {
		if left > n {
			left = n
		}
		_, _ = b.buf.Write(p[:left])
	}
	return n, nil
}

const curlMarker = "\n__CATBOX_CURL_META_350__ "
const curlWriteOut = curlMarker + "%{http_code} %{size_upload} %{size_download} %{time_total} %{http_version}\n"

type curlResponse struct {
	status         int
	sent, received int64
	elapsed        time.Duration
	protocol       string
	header         http.Header
	body           string
}

func parseCurlOutput(raw []byte) (curlResponse, error) {
	var r curlResponse
	i := bytes.LastIndex(raw, []byte(curlMarker))
	if i < 0 {
		return r, errors.New("missing curl response metadata")
	}
	fields := strings.Fields(string(raw[i+len(curlMarker):]))
	if len(fields) != 5 {
		return r, errors.New("invalid curl response metadata")
	}
	var err error
	r.status, err = strconv.Atoi(fields[0])
	if err != nil {
		return r, err
	}
	r.sent, err = strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return r, err
	}
	r.received, err = strconv.ParseInt(fields[2], 10, 64)
	if err != nil {
		return r, err
	}
	seconds, err := strconv.ParseFloat(fields[3], 64)
	if err != nil || seconds < 0 || seconds > 600 {
		return r, errors.New("invalid duration")
	}
	r.elapsed = time.Duration(seconds * float64(time.Second))
	r.protocol = fields[4]
	// --include includes the response headers. Proxy CONNECT headers are
	// suppressed, and informational 1xx blocks can precede the final response.
	input := bufio.NewReader(bytes.NewReader(raw[:i]))
	if r.status > 0 {
		for {
			line, e := input.ReadString('\n')
			if e != nil {
				return r, errors.New("missing HTTP response headers")
			}
			p := strings.Fields(line)
			if len(p) < 2 || !strings.HasPrefix(p[0], "HTTP/") {
				return r, errors.New("invalid HTTP response header")
			}
			status, e := strconv.Atoi(p[1])
			if e != nil {
				return r, e
			}
			h, e := textproto.NewReader(input).ReadMIMEHeader()
			if e != nil {
				return r, e
			}
			if status >= 100 && status < 200 {
				continue
			}
			if status != r.status {
				return r, errors.New("HTTP status mismatch")
			}
			r.header = http.Header(h)
			break
		}
	}
	body, err := io.ReadAll(input)
	if err != nil {
		return r, err
	}
	r.body = string(body)
	return r, nil
}

func (c *curlEngine) upload(api, path, hash string) (string, time.Duration, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, errors.New("不是普通文件")
	}
	limit := int64(maxFile)
	if strings.EqualFold(filepath.Ext(path), ".gif") {
		limit = 20_000_000
	}
	if info.Size() > limit {
		return "", 0, fmt.Errorf("文件超过 %d MB", limit/1_000_000)
	}
	config, err := curlHashConfig(hash)
	if err != nil {
		return "", 0, err
	}
	// Arguments are passed directly, without cmd.exe or PowerShell. Curl's
	// multipart quoted filenames support spaces, commas and semicolons.
	filename := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '_'
		}
		return r
	}, filepath.Base(path))
	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))
	if ct == "" {
		ct = "application/octet-stream"
	}
	form := "fileToUpload=@" + curlQuoted(path) + ";filename=" + curlQuoted(filename) + ";type=" + ct
	args := []string{"--disable", "--form-string", "reqtype=fileupload", "--config", "-", "--silent", "--show-error", "--globoff", "--proto", "=http,https", "--connect-timeout", "20", "--max-time", "300", "--retry", "0", "--include", "--suppress-connect-headers", "--write-out", curlWriteOut, "--form", form}
	args = append(args, c.networkArgs...)
	args = append(args, "--url", api)
	ctx, cancel := context.WithTimeout(context.Background(), 310*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.executable, args...)
	hideCurlWindow(cmd)
	cmd.Stdin = strings.NewReader(config)
	out := &boundedOutput{limit: 128 << 10}
	stderr := &boundedOutput{limit: 4096}
	cmd.Stdout = out
	cmd.Stderr = stderr
	start := time.Now()
	runErr := cmd.Run()
	exitCode := 0
	if runErr != nil {
		var ex *exec.ExitError
		if errors.As(runErr, &ex) {
			exitCode = ex.ExitCode()
		} else {
			return "", 0, &uploadIssue{message: "无法启动系统 cURL；请检查 Windows curl.exe", stop: true}
		}
	}
	if out.total > out.limit {
		return "", 0, &uploadIssue{message: "cURL 响应过大，已暂停；上传结果待确认", uncertain: true, stop: true}
	}
	r, parseErr := parseCurlOutput(out.buf.Bytes())
	if parseErr != nil {
		return "", 0, &uploadIssue{message: fmt.Sprintf("cURL exit=%d；无法解析响应（%s）；已暂停，请核对账户", exitCode, time.Since(start).Round(time.Millisecond)), uncertain: true, stop: true}
	}
	s := strings.TrimSpace(r.body)
	if runErr == nil && r.status == 200 && len(r.body) <= 8192 && linkRE.MatchString(s) {
		return s, 0, nil
	}
	// Only record a small redacted response excerpt. Do not log the child
	// stderr, config, command line, raw headers or local absolute path.
	s = strings.ReplaceAll(s, hash, "[已隐藏]")
	s = strings.ToValidUTF8(s, "?")
	rr := []rune(s)
	if len(rr) > 200 {
		s = string(rr[:200]) + "..."
	}
	if s == "" {
		s = "空响应"
	}
	details := fmt.Sprintf("cURL exit=%d; HTTP %d; HTTP/%s; 已发送 %d 字节; 响应 %d 字节; 耗时 %s; %s", exitCode, r.status, r.protocol, r.sent, r.received, r.elapsed.Round(time.Millisecond), s)
	response := &http.Response{StatusCode: r.status, Header: r.header}
	if r.status == 429 {
		d := retryAfter(response, 5*time.Second)
		return "", d, &uploadIssue{message: details + "; 请求频率限制", transient: true, retryAfter: d}
	}
	if r.status == 401 || r.status == 403 || r.status == 407 {
		return "", 0, &uploadIssue{message: details + "; 检查账户或网络", stop: true}
	}
	// Failed name resolution, connection or TLS verification before any body
	// was sent is a definite transport failure. Never weaken TLS settings.
	if r.status == 0 && r.sent == 0 && (exitCode == 5 || exitCode == 6 || exitCode == 7 || exitCode == 35 || exitCode == 60 || exitCode == 77) {
		return "", 0, &uploadIssue{message: details + "; 连接失败，已暂停", stop: true}
	}
	if runErr != nil || r.status == 0 || r.status >= 500 || r.status == 408 || (r.status >= 200 && r.status < 400) {
		var d time.Duration
		if r.header.Get("Retry-After") != "" {
			d = retryAfter(response, 0)
		}
		// One ambiguous response is enough: do not consume the remaining queue
		// while diagnosing the transport/API problem.
		return "", 0, &uploadIssue{message: details + "; 上传结果待确认，已暂停", uncertain: true, stop: true, retryAfter: d}
	}
	return "", 0, errors.New(details)
}
