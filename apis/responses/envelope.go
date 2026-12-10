// Package responses 定义出参 DTO、统一错误信封与错误码。
//
// 与 deeptalk 的 {code,msg,data} 不同：deepapps 是机器对机器的控制面，
// 成功直接返回资源对象，失败统一返回 {code,msg}。code 是稳定字符串，
// 调用方按它分支；msg 只给人看，不保证稳定。
package responses

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// 错误码常量。新增码必须同步更新 SPEC_v1.0.0.md 第 1 节。
const (
	// CodeUnauthorized 表示密钥缺失或错误。
	CodeUnauthorized = "unauthorized"
	// CodeInvalidArgument 表示参数格式或取值非法。
	CodeInvalidArgument = "invalid_argument"
	// CodeAppNotFound 表示应用不存在或不属于该 owner。
	CodeAppNotFound = "app_not_found"
	// CodeBuildNotFound 表示构建记录不存在。
	CodeBuildNotFound = "build_not_found"
	// CodeInvalidState 表示状态机不允许该操作。
	CodeInvalidState = "invalid_state"
	// CodeConflict 表示唯一约束冲突（slug 或名称）。
	CodeConflict = "conflict"
	// CodeSourceTooLarge 表示源码体积或条目数超限。
	CodeSourceTooLarge = "source_too_large"
	// CodeImageGone 表示镜像已被裁剪。
	CodeImageGone = "image_gone"
	// CodeContainerGone 表示容器不存在。
	CodeContainerGone = "container_gone"
	// CodeAppNotRunning 表示应用没有运行实例（调用应用接口时）。
	CodeAppNotRunning = "app_not_running"
	// CodeBaseImageDenied 表示基础镜像不在白名单。
	CodeBaseImageDenied = "base_image_denied"
	// CodeBuildFailed 表示构建同步阶段失败。
	CodeBuildFailed = "build_failed"
	// CodeQuotaExceeded 表示配额或队列超限。
	CodeQuotaExceeded = "quota_exceeded"
	// CodeDockerUnavailable 表示 Docker daemon 不可用。
	CodeDockerUnavailable = "docker_unavailable"
	// CodeInternal 表示未分类内部错误。
	CodeInternal = "internal_error"
)

// ErrorEnvelope 是唯一的失败响应结构。
type ErrorEnvelope struct {
	Code string `json:"code"` // 稳定错误码，见上方常量
	Msg  string `json:"msg"`  // 人可读说明（中文），仅供排障
}

// statusByCode 是错误码 → HTTP 状态的映射。
// HTTP 状态只做粗分类，调用方分支必须看 code。
var statusByCode = map[string]int{
	CodeUnauthorized:      http.StatusUnauthorized,
	CodeInvalidArgument:   http.StatusBadRequest,
	CodeAppNotFound:       http.StatusNotFound,
	CodeBuildNotFound:     http.StatusNotFound,
	CodeInvalidState:      http.StatusConflict,
	CodeConflict:          http.StatusConflict,
	CodeSourceTooLarge:    http.StatusRequestEntityTooLarge,
	CodeImageGone:         http.StatusGone,
	CodeContainerGone:     http.StatusGone,
	CodeAppNotRunning:     http.StatusServiceUnavailable,
	CodeBaseImageDenied:   http.StatusBadRequest,
	CodeBuildFailed:       http.StatusInternalServerError,
	CodeQuotaExceeded:     http.StatusTooManyRequests,
	CodeDockerUnavailable: http.StatusBadGateway,
	CodeInternal:          http.StatusInternalServerError,
}

// Fail 返回错误响应。
func Fail(c *gin.Context, code, msg string) {
	status, ok := statusByCode[code]
	if !ok {
		status = http.StatusInternalServerError
	}
	c.AbortWithStatusJSON(status, ErrorEnvelope{Code: code, Msg: msg})
}

// FailStatus 用显式 HTTP 状态返回错误（仅用于极少数需要覆盖映射的场景）。
func FailStatus(c *gin.Context, status int, code, msg string) {
	c.AbortWithStatusJSON(status, ErrorEnvelope{Code: code, Msg: msg})
}

// OK 返回成功响应。
func OK(c *gin.Context, data any) {
	c.JSON(http.StatusOK, data)
}

// Created 返回 201。
func Created(c *gin.Context, data any) {
	c.JSON(http.StatusCreated, data)
}

// Accepted 返回 202（异步接口：构建已入队）。
func Accepted(c *gin.Context, data any) {
	c.JSON(http.StatusAccepted, data)
}
