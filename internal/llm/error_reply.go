package llm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"

	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
)

// llmErrorType intentionally uses only known types and numeric status codes.
// Provider bodies, endpoint URLs and arbitrary error text stay in the log store.
func llmErrorType(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "请求超时"
	}
	if errors.Is(err, context.Canceled) {
		return "请求已取消"
	}
	if status, ok := modelservice.HTTPStatus(err); ok {
		if status >= 100 && status <= 599 {
			return fmt.Sprintf("Endpoint HTTP %d", status)
		}
		return "Endpoint 服务错误"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "请求超时"
	}
	var urlErr *url.Error
	if errors.Is(err, modelservice.ErrNetwork) || errors.As(err, &urlErr) {
		return "网络请求失败"
	}
	return "模型调用错误"
}
