package app

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// 调用应用的硬限制。
//
// 这条通道是给 agent 在对话里用的，不是通用 HTTP 代理：
// 没有上限的话，一个误写的请求就能把内存或带宽吃光。
const (
	invokeMaxReqBody  = 256 << 10 // 请求体 256KB
	invokeMaxRespBody = 1 << 20   // 响应体 1MB
	invokeDefaultTime = 30 * time.Second
	invokeMaxTime     = 120 * time.Second
)

// ErrInvalidInvoke 表示调用参数不合法（不是应用的问题）。
var ErrInvalidInvoke = errors.New("invoke request invalid")

// invokeMethods 是允许的方法白名单。
var invokeMethods = map[string]bool{
	http.MethodGet:    true,
	http.MethodPost:   true,
	http.MethodPut:    true,
	http.MethodPatch:  true,
	http.MethodDelete: true,
	http.MethodHead:   true,
}

// InvokeRequest 是一次应用调用。
type InvokeRequest struct {
	Method    string            // GET/POST/...，空则 GET
	Path      string            // 以 / 开头，例如 /api/sum
	Headers   map[string]string // 可选，附加请求头
	Body      string            // 可选请求体
	TimeoutMS int               // 可选，默认 30s，最大 120s
}

// InvokeResult 是应用返回的结果。
//
// 字段名用 snake_case：对外 JSON 与其它接口保持一致，
// 默认的 Go 字段名（Status/Body/DurationMS）会和整个项目的约定打架，
// 调用方按 snake_case 取值会全部拿不到。
type InvokeResult struct {
	Status     int               `json:"status"`      // HTTP 状态码
	Headers    map[string]string `json:"headers"`     // 精选响应头（不含 Set-Cookie 等敏感项）
	Body       string            `json:"body"`        // 响应体；二进制时为 base64
	Base64     bool              `json:"base64"`      // Body 是否为 base64
	Bytes      int               `json:"bytes"`       // 原始响应体字节数
	Truncated  bool              `json:"truncated"`   // 是否因超出上限被截断
	DurationMS int64             `json:"duration_ms"` // 耗时
}

// Invoke 在应用容器里执行一次 HTTP 调用。
//
// 用途：让 agent 把「AI 写出来的应用」当成一个工具来用——
// 应用不再只是一个页面，而是可以在对话里被调用、拿返回值的能力。
//
// 安全约束（都不可绕过）：
//   - 目标只能是本 owner 名下、当前运行中的应用容器，**不接受任意 URL**（防 SSRF）；
//   - 路径必须是 / 开头的相对路径，不能带 scheme 或主机；
//   - 方法在白名单内；请求体 256KB、响应体 1MB、超时 120s 封顶。
func (s *Service) Invoke(ctx context.Context, owner uint64, appID string, in InvokeRequest) (*InvokeResult, error) {
	// 1) 先按 owner 校验归属：越权与不存在都按「不存在」处理，不泄漏。
	var a App
	if err := s.db.WithContext(ctx).Where("id = ? AND owner = ?", appID, owner).First(&a).Error; err != nil {
		return nil, ErrNotFound
	}
	// 2) 参数校验。
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	if method == "" {
		method = http.MethodGet
	}
	if !invokeMethods[method] {
		return nil, fmt.Errorf("%w: 不支持的方法 %q", ErrInvalidInvoke, in.Method)
	}
	path, err := normalizeInvokePath(in.Path)
	if err != nil {
		return nil, err
	}
	if len(in.Body) > invokeMaxReqBody {
		return nil, fmt.Errorf("%w: 请求体超过 %d 字节", ErrInvalidInvoke, invokeMaxReqBody)
	}

	timeout := invokeDefaultTime
	if in.TimeoutMS > 0 {
		timeout = time.Duration(in.TimeoutMS) * time.Millisecond
	}
	if timeout > invokeMaxTime {
		timeout = invokeMaxTime
	}

	// 3) 解析容器地址（以 Docker 实况为准）；若已被 TTL 回收则按需冷启动，
	//    与页面访问同一个语义：链接还有效，就不该给调用方 503。
	target, err := s.EnsureRunning(ctx, appID, 25*time.Second)
	if err != nil {
		if errors.Is(err, ErrColdStartTimeout) {
			return nil, fmt.Errorf("应用正在启动，请稍后重试")
		}
		return nil, err
	}

	// 4) 发请求。
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader
	if in.Body != "" {
		body = strings.NewReader(in.Body)
	}
	url := fmt.Sprintf("http://%s:%d%s", target.IP, target.Port, path)
	req, err := http.NewRequestWithContext(reqCtx, method, url, body)
	if err != nil {
		return nil, fmt.Errorf("构造请求: %w", err)
	}
	req.Header.Set("User-Agent", "deepapps-invoke/1")
	req.Header.Set("X-Deepapps-Invoke", "1")
	for k, v := range in.Headers {
		// 只允许普通请求头：Host / Connection 之类改了就破坏语义。
		lower := strings.ToLower(k)
		if lower == "host" || lower == "connection" || lower == "content-length" {
			continue
		}
		req.Header.Set(k, v)
	}

	started := time.Now()
	resp, err := s.invokeClient().Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("调用超时（%s）", timeout)
		}
		return nil, fmt.Errorf("调用应用失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, invokeMaxRespBody+1))
	if readErr != nil {
		return nil, fmt.Errorf("读取响应: %w", readErr)
	}
	truncated := len(raw) > invokeMaxRespBody
	if truncated {
		raw = raw[:invokeMaxRespBody]
	}

	// 5) 组织结果：文本直接给字符串，二进制转 base64（模型读不了乱码）。
	text := string(raw)
	b64 := false
	if len(raw) > 0 && !utf8.Valid(raw) {
		text = encodeBase64(raw)
		b64 = true
	}

	return &InvokeResult{
		Status:     resp.StatusCode,
		Headers:    pickHeaders(resp.Header),
		Body:       text,
		Base64:     b64,
		Bytes:      len(raw),
		Truncated:  truncated,
		DurationMS: time.Since(started).Milliseconds(),
	}, nil
}

// invokeClient 是调用应用用的 client。
//
// 不走默认 Transport：应用都在本机网络里，没必要走代理；也不跟随重定向——
// 重定向目标可能是任意外部地址，跟过去等于绕开了「只允许调用本应用」的约束。
func (s *Service) invokeClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			MaxIdleConns:        8,
			IdleConnTimeout:     30 * time.Second,
			DisableCompression:  false,
			TLSHandshakeTimeout: 5 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// normalizeInvokePath 校验调用路径。
func normalizeInvokePath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "/", nil
	}
	if strings.Contains(p, "://") || strings.HasPrefix(p, "//") {
		return "", fmt.Errorf("%w: 路径不能包含主机或协议（只接受 / 开头的相对路径）", ErrInvalidInvoke)
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: 路径必须以 / 开头", ErrInvalidInvoke)
	}
	if strings.ContainsAny(p, "\r\n\x00") {
		return "", fmt.Errorf("%w: 路径含非法字符", ErrInvalidInvoke)
	}
	return p, nil
}

// pickHeaders 只回传对调用方有用的响应头。
func pickHeaders(h http.Header) map[string]string {
	keep := []string{"Content-Type", "Content-Length", "Cache-Control", "Location", "ETag", "Last-Modified"}
	out := make(map[string]string, len(keep))
	for _, k := range keep {
		if v := h.Get(k); v != "" {
			out[k] = v
		}
	}
	return out
}

// encodeBase64 用标准编码（RFC 4648），模型侧可以直接解码。
func encodeBase64(raw []byte) string {
	return base64.StdEncoding.EncodeToString(raw)
}
