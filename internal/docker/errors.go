package docker

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"syscall"

	"github.com/docker/docker/client"
	"github.com/docker/docker/errdefs"
)

// 归一化后的领域错误。
// 业务层只关心这几类：不存在、状态冲突、daemon 不可用、其它。
// 把 SDK 的 errdefs 转成它们，是为了让 internal/app 不必 import docker 的底层包。
var (
	// ErrNotFound 表示容器/镜像/网络/卷不存在。
	ErrNotFound = errors.New("docker: not found")
	// ErrConflict 表示名称冲突或状态冲突（例如同名容器已存在）。
	ErrConflict = errors.New("docker: conflict")
	// ErrUnavailable 表示 daemon 不可达或调用超时。
	ErrUnavailable = errors.New("docker: unavailable")
	// ErrNotRunning 表示容器未运行（采样 stats 时出现）。
	ErrNotRunning = errors.New("docker: container not running")
)

// normalize 把 SDK 错误归一为领域错误。
// 注意：只有明确可判定的错误才转换，其余原样返回并保留原始信息，
// 免得把「daemon 内部错误」误报成「不存在」而触发错误的恢复逻辑。
func normalize(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errdefs.IsNotFound(err):
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	case errdefs.IsConflict(err):
		return fmt.Errorf("%w: %v", ErrConflict, err)
	case errdefs.IsUnavailable(err), errdefs.IsDeadline(err), errdefs.IsCancelled(err):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	// SDK 对「socket 不存在 / 连接被拒 / 权限不足」不会包成 errdefs 类型，
	// 而是原样的 *url.Error + syscall 错误。这类错误如果不归一成 ErrUnavailable，
	// 就会被上层当成「未知内部错误」返回 500，而正确语义是 502 可重试。
	case isConnError(err):
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	default:
		return err
	}
}

// isConnError 判断是否为「连不上 daemon」类错误。
//
// 分两层判断：
//  1. SDK 自己包装的 errConnectionFailed（消息是 "Cannot connect to the Docker daemon ..."），
//     它既不是 syscall 错误也不满足 errdefs，必须用 SDK 的判定函数；
//  2. 原始 syscall / net 错误（有些调用路径会直接透出）。
func isConnError(err error) bool {
	if client.IsErrConnectionFailed(err) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, syscall.EACCES) ||
		errors.Is(err, os.ErrPermission) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return false
}

// IsNotFound 判断错误是否为「不存在」。
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// IsConflict 判断错误是否为「冲突」。
func IsConflict(err error) bool { return errors.Is(err, ErrConflict) }

// IsUnavailable 判断错误是否为「daemon 不可用」。
func IsUnavailable(err error) bool { return errors.Is(err, ErrUnavailable) }
