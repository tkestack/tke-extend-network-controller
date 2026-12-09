package portpool

import (
	"context"
	"fmt"
	"strings"

	networkingv1alpha1 "github.com/tkestack/tke-extend-network-controller/api/v1alpha1"
	"github.com/tkestack/tke-extend-network-controller/pkg/kube"

	"github.com/pkg/errors"
	"github.com/tkestack/tke-extend-network-controller/internal/constant"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

type PortPools map[string]*PortPool

func (pp PortPools) Sub(poolNames ...string) (PortPools, error) {
	sub := make(PortPools)
	for _, poolName := range poolNames {
		if pool, exists := pp[poolName]; exists {
			sub[poolName] = pool
		} else {
			return nil, &ErrPoolNotFound{Pool: poolName}
		}
	}
	return sub, nil
}

func (pp PortPools) Names() string {
	names := []string{}
	for name := range pp {
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

// 从所有端口池中都分配出指定端口，不同端口池可分配不同端口
func (pp PortPools) allocatePortAcrossPools(
	ctx context.Context,
	startPort, endPort, quota, segmentLength uint16, protocol string, holder Holder, portTaken portTakenFunc,
) PortAllocations {
	log.FromContext(ctx).V(5).Info("allocatePortAcrossPools", "pools", pp.Names(), "startPort", startPort, "endPort", endPort, "segmentLength", segmentLength)
	var allocatedPorts PortAllocations
	for _, pool := range pp { // 遍历所有端口池（由于不需要保证所有端口池的端口号相同，因此外层循环直接遍历端口池）
		// 尝试分配端口
		result, quotaExceeded := pool.AllocatePortFromRange(ctx, startPort, endPort, quota, segmentLength, protocol, holder, portTaken)
		if quotaExceeded { // 超配额，不可能分配成功，不再继续尝试
			allocatedPorts.Release()
			return nil
		}
		if len(result) > 0 { // 该端口池分配到了端口，追加到结果中
			allocatedPorts = append(allocatedPorts, result...)
			log.FromContext(ctx).V(5).Info("allocated port", "pool", pool.Name, "ports", allocatedPorts)
		} else { // 只要有一个端口池分配失败，则认为无法分配，释放已分配端口，等待 lb 扩容
			allocatedPorts.Release()
			return nil
		}
	}
	// 所有端口池都分配成功，返回结果
	return allocatedPorts
}

// 从所有端口池中都分配出指定端口，不同端口池必须分配相同端口
func (pp PortPools) allocateSamePortAcrossPools(
	ctx context.Context,
	startPort, endPort, quota, segmentLength uint16, protocol string, holder Holder, portTaken portTakenFunc,
) PortAllocations {
	log.FromContext(ctx).V(5).Info("allocateSamePortAcrossPools", "pools", pp.Names(), "startPort", startPort, "endPort", endPort, "segmentLength", segmentLength)
LOOP_PORT:
	for port := startPort; port <= endPort; port += segmentLength { // 遍历所有端口号，确保所有端口池都能分配到相同端口号
		endPort := uint16(0)
		if segmentLength > 1 {
			endPort = port + segmentLength - 1
		}
		var allocatedPorts PortAllocations
		for _, pool := range pp { // 在所有端口池中查找可用端口，TCP 和 UDP 端口号相同且都未被分配，则分配此端口号
			results, quotaExceeded := pool.AllocatePort(ctx, int64(quota), port, endPort, protocol, holder, portTaken)
			if quotaExceeded {
				allocatedPorts.Release()
				return nil
			}
			if len(results) > 0 {
				// 此端口池分配到了此端口，追加到结果中
				allocatedPorts = append(allocatedPorts, results...)
			} else { // 有端口池无法分配此端口号，释放已分配端口，换下一个端口
				allocatedPorts.Release()
				continue LOOP_PORT
			}
		}
		// 分配结束，返回结果可能为空）
		return allocatedPorts
	}
	// 所有端口池都无法分配，返回空结果
	return nil
}

var (
	ErrQuotaNotEqual          = errors.New("quota not equal")
	ErrQuotaNotFound          = errors.New("quota not found")
	ErrPortPoolNotAllocatable = errors.New("port pool not allocatable")
)

func portsToAllocate(port, endPort uint16, protocol string) (ports []ProtocolPort) {
	if protocol == constant.ProtocolTCPUDP {
		ports = append(ports, ProtocolPort{
			Port:     port,
			Protocol: constant.ProtocolTCP,
			EndPort:  endPort,
		})
		ports = append(ports, ProtocolPort{
			Port:     port,
			Protocol: constant.ProtocolUDP,
			EndPort:  endPort,
		})
	} else {
		ports = append(ports, ProtocolPort{
			Port:     port,
			Protocol: protocol,
			EndPort:  endPort,
		})
	}
	return
}

// checkPortPoolAllocatable 根据查询端口池 CR 的结果判断是否允许继续分配端口。
// 必须先处理 err 再读取 Status：查询失败时 cpp 可能为 nil，直接读 Status 会 panic，
// 或把查询错误误判为「池不可分配」。NotFound 转成带池名的 ErrPoolNotFound；
// 删除标记 / Deleting 优先于 Active 检查；其余非 Active 状态仍按不可分配处理。
func checkPortPoolAllocatable(cpp *networkingv1alpha1.CLBPortPool, err error, poolName string) error {
	if err != nil {
		if apierrors.IsNotFound(errors.Cause(err)) {
			return &ErrPoolNotFound{Pool: poolName}
		}
		return errors.WithStack(err)
	}
	if cpp == nil {
		return &ErrPoolNotFound{Pool: poolName}
	}
	if !cpp.DeletionTimestamp.IsZero() || cpp.Status.State == networkingv1alpha1.CLBPortPoolStateDeleting {
		return ErrPortPoolNotAllocatable
	}
	if cpp.Status.State != networkingv1alpha1.CLBPortPoolStateActive {
		return ErrPortPoolNotAllocatable
	}
	return nil
}

// 从一个或多个端口池中分配一个指定协议的端口，分配成功返回端口号，失败返回错误
func (pp PortPools) AllocatePort(ctx context.Context, protocol string, useSamePortAcrossPools bool, holder Holder, portTaken portTakenFunc) (ports PortAllocations, err error) {
	startPort := uint16(0)
	endPort := uint16(65535)
	segmentLength := uint16(0)
	quota := uint16(0)
	for _, portPool := range pp {
		cpp, getErr := kube.GetCLBPortPool(ctx, portPool.Name)
		// 先判断查询错误，再读取 cpp.Status，避免读到空对象或把查询错误当成池不可分配。
		if err := checkPortPoolAllocatable(cpp, getErr, portPool.Name); err != nil {
			return nil, err
		}
		if cpp.Spec.StartPort > startPort {
			startPort = cpp.Spec.StartPort
		}
		if cpp.Spec.EndPort != nil && *cpp.Spec.EndPort < endPort {
			endPort = *cpp.Spec.EndPort
		}

		if segmentLength == 0 {
			if cpp.Spec.SegmentLength != nil {
				segmentLength = *cpp.Spec.SegmentLength
			}
		} else {
			if cpp.Spec.SegmentLength != nil && *cpp.Spec.SegmentLength != segmentLength {
				return nil, ErrSegmentLengthNotEqual
			}
		}
		if quota == 0 {
			if cpp.Status.Quota != quota {
				quota = cpp.Status.Quota
			}
		} else {
			if cpp.Status.Quota != quota {
				return nil, ErrQuotaNotEqual
			}
		}
	}

	if startPort > endPort {
		return nil, fmt.Errorf("there is no intersection between port ranges of port pools: %s", pp.Names())
	}
	if quota == 0 {
		return nil, ErrQuotaNotFound
	}
	if segmentLength == 0 {
		segmentLength = 1
	}

	if useSamePortAcrossPools {
		ports = pp.allocateSamePortAcrossPools(ctx, startPort, endPort, quota, segmentLength, protocol, holder, portTaken)
	} else {
		ports = pp.allocatePortAcrossPools(ctx, startPort, endPort, quota, segmentLength, protocol, holder, portTaken)
	}
	return ports, nil
}
