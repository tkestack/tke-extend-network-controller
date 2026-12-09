package portpool

import (
	"fmt"

	"k8s.io/apimachinery/pkg/types"
)

// Holder 标识一个端口分配记录的持有者（CLBPodBinding / CLBNodeBinding）。
//
// 使用 binding 的 UID 而不是名称：滚动更新时同名对象会被删除重建，旧对象的
// cleanup / 回滚如果只按 (pool, lb, port) 释放，会把新对象刚分配的端口抹掉，
// 随后端口被二次分配给另一个 Pod，两边都显示 Bound。
type Holder struct {
	// 持有者 binding 的 UID
	UID types.UID
	// 端口池 UID，用于识别同名端口池被删除重建
	PoolUID   types.UID
	Kind      string
	Namespace string
	Name      string
}

// IsEmpty 判断持有者身份是否缺失。历史数据或遗漏赋值时一律视为不匹配，
// 不能让空身份通过所有权校验。
func (h Holder) IsEmpty() bool {
	return h.UID == ""
}

// SameOwner 判断两个持有者是否为同一个对象。
func (h Holder) SameOwner(other Holder) bool {
	return h.UID != "" && h.UID == other.UID
}

func (h Holder) String() string {
	if h.Kind == "" {
		return string(h.UID)
	}
	if h.Namespace == "" {
		return fmt.Sprintf("%s/%s(%s)", h.Kind, h.Name, h.UID)
	}
	return fmt.Sprintf("%s/%s/%s(%s)", h.Kind, h.Namespace, h.Name, h.UID)
}

// ReleaseResult 描述一次释放请求的结果。
type ReleaseResult int

const (
	// ReleaseNotFound 端口没有分配记录，通常是重复清理，幂等忽略
	ReleaseNotFound ReleaseResult = iota
	// ReleaseNotOwner 端口存在分配记录但持有者不匹配，拒绝释放并告警
	ReleaseNotOwner
	// ReleaseOK 释放成功
	ReleaseOK
)

// AllocationRecord 是从 CPB/CNB status 汇总出的一条已分配端口记录，
// 用于在启动或周期对账时重建内存分配表。
type AllocationRecord struct {
	Pool string
	LBKey
	ProtocolPort
	Holder    Holder
	CreatedAt int64 // UnixNano，取自 binding 的 creationTimestamp，用于冲突时确定保留方
}

// Conflict 描述一个被多个持有者同时声明的端口。
type Conflict struct {
	Pool string
	LBKey
	ProtocolPort
	Winner Holder
	Losers []Holder
}

func (c Conflict) String() string {
	return fmt.Sprintf(
		"port %s/%s:%d-%d/%s declared by %s and %v",
		c.Pool, c.LBKey.LbId, c.ProtocolPort.Port, c.ProtocolPort.EndPort, c.ProtocolPort.Protocol,
		c.Winner, c.Losers,
	)
}
