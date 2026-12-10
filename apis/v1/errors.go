package v1

import (
	"errors"
	"log/slog"

	"github.com/gin-gonic/gin"

	"deepapps/apis/responses"
	"deepapps/internal/app"
	"deepapps/internal/build"
	"deepapps/internal/docker"
)

// fail 把领域错误映射成对外的错误码。
//
// 统一放在这里的好处：错误码只在 SPEC 里定义一次，控制器不会各写各的。
// 顺序很重要——先判最具体的哨兵错误，最后才是兜底。
func fail(c *gin.Context, logger *slog.Logger, err error) {
	switch {
	case errors.Is(err, app.ErrNotFound):
		responses.Fail(c, responses.CodeAppNotFound, "应用不存在")
	case errors.Is(err, build.ErrNotFound):
		responses.Fail(c, responses.CodeBuildNotFound, "构建记录不存在")
	case errors.Is(err, app.ErrInvalidState):
		responses.Fail(c, responses.CodeInvalidState, err.Error())
	case errors.Is(err, app.ErrConflict):
		responses.Fail(c, responses.CodeConflict, err.Error())
	case errors.Is(err, app.ErrImageGone):
		responses.Fail(c, responses.CodeImageGone, err.Error())
	case errors.Is(err, app.ErrNotRunning):
		responses.Fail(c, responses.CodeAppNotRunning, "应用当前未运行")
	case errors.Is(err, app.ErrInvalidInvoke):
		responses.Fail(c, responses.CodeInvalidArgument, err.Error())
	case errors.Is(err, app.ErrContainerGone):
		responses.Fail(c, responses.CodeContainerGone, "容器不存在，请先启动应用")
	case errors.Is(err, app.ErrQuotaExceeded), errors.Is(err, build.ErrQueueFull):
		responses.Fail(c, responses.CodeQuotaExceeded, err.Error())
	case errors.Is(err, app.ErrBaseImageDenied):
		responses.Fail(c, responses.CodeBaseImageDenied, err.Error())
	case errors.Is(err, app.ErrSourceTooLarge):
		responses.Fail(c, responses.CodeSourceTooLarge, err.Error())
	case errors.Is(err, app.ErrInvalidArgument):
		responses.Fail(c, responses.CodeInvalidArgument, err.Error())
	case errors.Is(err, build.ErrNoPending):
		responses.Fail(c, responses.CodeInvalidState, err.Error())
	case errors.Is(err, docker.ErrUnavailable):
		responses.Fail(c, responses.CodeDockerUnavailable, "Docker daemon 不可用，请稍后重试")
	default:
		// 未分类错误：记 ERROR + 堆栈线索，对外只给通用文案，不泄漏内部细节。
		logger.Error("未分类错误",
			"path", c.FullPath(),
			"err", err)
		responses.Fail(c, responses.CodeInternal, "服务内部错误")
	}
}

// bindErr 统一处理参数绑定错误。
func bindErr(c *gin.Context) {
	responses.Fail(c, responses.CodeInvalidArgument, "参数格式不合法")
}
