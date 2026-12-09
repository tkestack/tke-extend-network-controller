package clb

import (
	"strings"

	"github.com/pkg/errors"
)

func IsLbIdNotFoundError(err error) bool {
	return strings.Contains(err.Error(), "InvalidParameter.LBIdNotFound")
}

func IsLoadBalancerNotExistsError(err error) bool {
	return strings.Contains(err.Error(), "LoadBalancer not exist") || strings.Contains(err.Error(), "LB not exist")
}

func IsRequestLimitExceededError(err error) bool {
	return strings.Contains(err.Error(), "RequestLimitExceeded")
}

// IsResourceInOperatingError 判断是否为 CLB desState 冲突错误。
// 当 CLB 正在处理其它任务（desState 非 normal）时，写操作会返回
// FailedOperation.ResourceInOperating，需要退避后重试。
func IsResourceInOperatingError(err error) bool {
	return strings.Contains(err.Error(), "FailedOperation.ResourceInOperating")
}

func IsPortCheckFailedError(err error) bool {
	return strings.Contains(err.Error(), "InvalidParameter.PortCheckFailed")
}

// IsDuplicatePortsError 判断云 API 是否因为同一请求内端口重复而拒绝创建。
// 错误信息为 InvalidParameter: Dumplicate ports（云 API 原文拼写）。
func IsDuplicatePortsError(err error) bool {
	return strings.Contains(err.Error(), "Dumplicate ports")
}

func IsListenerNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrListenerNotFound) || errors.Cause(err) == ErrListenerNotFound {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "InvalidParameter") &&
		strings.Contains(msg, "ListenerId") &&
		strings.Contains(msg, "not found")
}

// ErrDuplicatePortInBatch 表示同一批 CreateListener 请求里出现了重复端口。
// 该任务被单独失败，不会拖累同批其它任务的创建。
var ErrDuplicatePortInBatch = errors.New("duplicate port in the same batch")
