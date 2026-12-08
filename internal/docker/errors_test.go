package docker

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

// TestNormalizeConnectionErrors 覆盖「daemon 连不上」被归一成 ErrUnavailable。
//
// 这是真实踩过的坑：socket 不存在时 SDK 返回的是 *url.Error 包着 syscall.ENOENT，
// 不归一化就会被上层映射成 500 internal_error，而正确语义是 502 docker_unavailable。
func TestNormalizeConnectionErrors(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{
			name: "socket 不存在",
			err: &url.Error{Op: "Post", URL: "http://unix/containers/x/stop",
				Err: &net.OpError{Op: "dial", Net: "unix", Err: syscall.ENOENT}},
		},
		{
			name: "连接被拒",
			err:  &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED},
		},
		{
			name: "权限不足",
			err:  &os.PathError{Op: "dial", Path: "/var/run/docker.sock", Err: syscall.EACCES},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := normalize(tc.err)
			if !errors.Is(got, ErrUnavailable) {
				t.Fatalf("应归一为 ErrUnavailable，实际 %v", got)
			}
		})
	}
}

// TestNormalizeKeepsUnknown 覆盖「未分类错误原样返回」：
// 不要把 daemon 的内部错误误判成「不存在」而触发错误的恢复逻辑。
func TestNormalizeKeepsUnknown(t *testing.T) {
	raw := errors.New("some internal failure")
	if got := normalize(raw); !errors.Is(got, raw) {
		t.Fatalf("未知错误应原样返回，实际 %v", got)
	}
}

// TestNormalizeNil 覆盖 nil 透传。
func TestNormalizeNil(t *testing.T) {
	if err := normalize(nil); err != nil {
		t.Fatalf("nil 应返回 nil，实际 %v", err)
	}
}

// TestIsHelpers 覆盖三个判定辅助函数。
func TestIsHelpers(t *testing.T) {
	nf := fmt.Errorf("%w: x", ErrNotFound)
	if !IsNotFound(nf) || IsConflict(nf) || IsUnavailable(nf) {
		t.Fatal("IsNotFound 判定错误")
	}
	un := fmt.Errorf("%w: x", ErrUnavailable)
	if !IsUnavailable(un) || IsNotFound(un) {
		t.Fatal("IsUnavailable 判定错误")
	}
}
