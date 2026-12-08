// Package middleware 提供鉴权、请求 ID、panic 兜底与访问日志。
package middleware

import (
	"crypto/subtle"
	"fmt"

	"github.com/gin-gonic/gin"

	"deepapps/apis/responses"
)

// ctxOwnerKey 是 owner 在 gin.Context 里的键。
const ctxOwnerKey = "deepapps.owner"

// Auth 校验调用方密钥。
//
// 用 subtle.ConstantTimeCompare 做定长时间比较：普通 == 会在第一个不同字节处返回，
// 攻击者可以用响应时间差逐字节猜出密钥。这里连「密钥缺失」与「密钥错误」
// 都不区分，避免再泄漏一个比特。
func Auth(apiKey string) gin.HandlerFunc {
	expected := []byte(apiKey)
	return func(c *gin.Context) {
		got := []byte(c.GetHeader("X-Deepapps-Key"))
		if len(got) != len(expected) || subtle.ConstantTimeCompare(got, expected) != 1 {
			responses.Fail(c, responses.CodeUnauthorized, "调用方密钥缺失或错误")
			return
		}
		c.Next()
	}
}

// Owner 解析 X-Deepapps-Owner 并放进上下文。
//
// owner 是所有应用操作的隔离维度：所有查询都带 owner 条件，
// 越权访问统一按「不存在」处理（404），不泄漏 app 是否真实存在。
func Owner() gin.HandlerFunc {
	return func(c *gin.Context) {
		raw := c.GetHeader("X-Deepapps-Owner")
		var owner uint64
		if raw == "" {
			responses.Fail(c, responses.CodeInvalidArgument, "缺少 X-Deepapps-Owner 请求头")
			return
		}
		if _, err := fmt.Sscanf(raw, "%d", &owner); err != nil || owner == 0 {
			responses.Fail(c, responses.CodeInvalidArgument, "X-Deepapps-Owner 必须是正整数")
			return
		}
		c.Set(ctxOwnerKey, owner)
		c.Next()
	}
}

// OwnerFrom 从上下文取 owner。必须在 Owner 中间件之后调用。
func OwnerFrom(c *gin.Context) uint64 {
	v, ok := c.Get(ctxOwnerKey)
	if !ok {
		return 0
	}
	owner, _ := v.(uint64)
	return owner
}
