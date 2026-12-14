package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

type NetworkOptions struct {
	Engine        string `json:"engine"`
	Mode          string `json:"mode"`
	Proxy         string `json:"proxy"`
	Compatibility bool   `json:"compatibility"`
}

type systemProxy struct {
	enabled        bool
	server, bypass string
	automatic      bool
}

func checkedProxy(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("\u8bf7\u8f93\u5165\u4ee3\u7406\u5730\u5740")
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Hostname() == "" || u.Port() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return nil, errors.New("\u4ee3\u7406\u5730\u5740\u683c\u5f0f\u9519\u8bef\uff1b\u9700\u8981 HTTP/HTTPS/SOCKS5 \u5730\u5740\u548c\u7aef\u53e3\uff0c\u4e0d\u542b\u8ba4\u8bc1\u4fe1\u606f")
	}
	return u, nil
}

func systemProxyFor(s systemProxy, target *url.URL) (*url.URL, bool, error) {
	if !s.enabled || strings.TrimSpace(s.server) == "" {
		return nil, false, nil
	}
	host := strings.ToLower(target.Hostname())
	for _, raw := range strings.Split(s.bypass, ";") {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == "<local>" && !strings.Contains(host, ".") {
			return nil, true, nil
		}
		p = strings.TrimPrefix(p, "https://")
		p = strings.TrimPrefix(p, "http://")
		if p == host || p == strings.ToLower(target.Host) {
			return nil, true, nil
		}
		if ok, _ := path.Match(p, host); ok {
			return nil, true, nil
		}
	}
	server := strings.TrimSpace(s.server)
	if strings.Contains(server, "=") {
		var selected string
		for _, field := range strings.Split(server, ";") {
			k, v, ok := strings.Cut(field, "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), target.Scheme) {
				selected = strings.TrimSpace(v)
				break
			}
		}
		if selected == "" {
			return nil, true, nil
		}
		server = selected
	}
	u, err := checkedProxy(server)
	return u, true, err
}

func networkClient(opts NetworkOptions, api string) (*http.Client, string, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	label := "Go \u73af\u5883\u53d8\u91cf\u4ee3\u7406/\u76f4\u8fde"
	target, err := url.Parse(api)
	if err != nil {
		return nil, "", errors.New("\u4e0a\u4f20\u63a5\u53e3\u5730\u5740\u65e0\u6548")
	}
	switch opts.Mode {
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
				t.Proxy = nil
				label = "Windows \u4ee3\u7406\u6392\u9664/\u76f4\u8fde"
			} else {
				t.Proxy = http.ProxyURL(p)
				label = "Windows \u624b\u52a8\u7cfb\u7edf\u4ee3\u7406"
			}
		} else if cfg.automatic {
			label += " (PAC/WPAD \u672a\u89e3\u6790)"
		} else {
			label += " (\u65e0 Windows \u624b\u52a8\u4ee3\u7406)"
		}
	case "manual":
		p, err := checkedProxy(opts.Proxy)
		if err != nil {
			return nil, "", err
		}
		t.Proxy = http.ProxyURL(p)
		label = "\u624b\u52a8\u6307\u5b9a\u4ee3\u7406 (" + p.Scheme + ")"
	case "env":
	case "direct":
		t.Proxy = nil
		label = "系统路由（不使用 HTTP/SOCKS 代理）"
	default:
		return nil, "", errors.New("\u672a\u77e5\u7f51\u7edc\u6a21\u5f0f")
	}
	if opts.Compatibility {
		t.ForceAttemptHTTP2 = false
		t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		t.DisableKeepAlives = true
		label += " / HTTP/1.1"
	}
	return &http.Client{Transport: t, Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, label, nil
}

func requestDetails(resp *http.Response, written bool, reused bool, requestLength int64) string {
	return fmt.Sprintf("; %s; \u8bf7\u6c42\u4f53 %d \u5b57\u8282; \u53d1\u9001\u5b8c\u6210=%t; \u590d\u7528\u8fde\u63a5=%t; \u58f0\u660e\u54cd\u5e94\u957f\u5ea6=%d", resp.Proto, requestLength, written, reused, resp.ContentLength)
}
