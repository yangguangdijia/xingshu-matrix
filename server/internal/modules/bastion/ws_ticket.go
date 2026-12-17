package bastion

// ws_ticket.go：堡垒机 WebSocket 的认证方式。
//
// 浏览器 WebSocket 无法设置 Authorization 头，过去只能把 access_token 放进 URL（会进入访问日志、
// 浏览器历史与代理日志）。现在复用平台级一次性票据：先用 Bearer 认证 POST /api/v1/auth/ws-ticket
// 换一张 30 秒、只能用一次的票据，再在 WebSocket URL 上带 ?ticket=（platformops.WSTicketAuth
// 在认证中间件之前兑现票据，并重新校验原登录会话）。
// 旧的 ?access_token= 连接方式由 MATRIX_BASTION_WS_ACCESS_TOKEN=true 打开，默认关闭。

import (
	"os"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/platformops"
)

func legacyWSTokenAllowed() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("MATRIX_BASTION_WS_ACCESS_TOKEN")))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

// rejectLegacyQueryToken 在兼容开关关闭时拒绝通过 ?access_token= 认证的 WebSocket 连接。
// 返回 true 表示已拒绝。票据兑现后请求带有 Authorization 头，不受影响。
func rejectLegacyQueryToken(c *gin.Context) bool {
	if platformops.ViaTicket(c) || c.GetHeader("Authorization") != "" || c.Query("access_token") == "" {
		return false
	}
	if legacyWSTokenAllowed() {
		return false
	}
	httpx.Fail(c, httpx.Unauthorized("请先通过 POST /api/v1/auth/ws-ticket 换取一次性票据，再用 ?ticket= 连接"))
	return true
}
