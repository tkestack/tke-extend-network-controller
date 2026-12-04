package clb

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	clb "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/clb/v20180317"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"github.com/tkestack/tke-extend-network-controller/pkg/util"
)

type CreateListenerTask struct {
	Ctx                 context.Context
	Region              string
	LbId                string
	CertId              string
	Port                int64
	Protocol            string
	ExtensiveParameters string
	Result              chan *ListenerResult
}

type ListenerResult struct {
	ListenerId string
	Err        error
}

func (t *CreateListenerTask) GetLbId() string {
	return t.LbId
}

func (t *CreateListenerTask) GetRegion() string {
	return t.Region
}

var CreateListenerChan = make(chan *CreateListenerTask, 100)

type listenerKey struct {
	Protocol            string
	CertId              string
	ExtensiveParameters string
}

const TkeListenerName = "TKE-LISTENER"

// CreateListener API 的 Ports 数组最大长度限制
// 腾讯云 API 限制：Length of .Ports should be less than 50
const maxPortsPerCreateListenerRequest = 49

func doBatchCreateListener(apiName, region, lbId, protocol, certId, extensiveParameters string, tasks []*CreateListenerTask) (listenerIds []string, err error) {
	res, err := ApiCall(context.Background(), true, apiName, region, func(ctx context.Context, client *clb.Client) (req *clb.CreateListenerRequest, res *clb.CreateListenerResponse, err error) {
		req = clb.NewCreateListenerRequest()
		req.LoadBalancerId = &lbId
		// IPv6 CLB 的健康检查源 IP 只能使用 VIP (SourceIpType=0)
		sourceIpType := int64(1)
		if isIPv6CLB(ctx, lbId, region) {
			sourceIpType = 0
		}
		req.HealthCheck = &clb.HealthCheck{
			HealthSwitch: common.Int64Ptr(0),
			SourceIpType: &sourceIpType,
		}
		if certId != "" {
			req.Certificate = &clb.CertificateInput{
				SSLMode: common.StringPtr("UNIDIRECTIONAL"),
				CertId:  &certId,
			}
		}
		if extensiveParameters != "" {
			err = json.Unmarshal([]byte(extensiveParameters), req)
			if err != nil {
				err = errors.WithStack(err)
				return
			}
		}
		req.Protocol = &protocol
		for _, task := range tasks {
			req.Ports = append(req.Ports, common.Int64Ptr(task.Port))
			req.ListenerNames = append(req.ListenerNames, common.StringPtr(TkeListenerName))
		}
		res, err = client.CreateListener(req)
		if err == nil && len(res.Response.ListenerIds) != len(tasks) {
			err = fmt.Errorf("number of listener created is not match, expect %d got %d", len(tasks), len(res.Response.ListenerIds))
		}
		return
	})
	if err != nil {
		err = errors.WithStack(err)
		return
	}
	listenerIds = util.ConvertPtrSlice(res.Response.ListenerIds)
	_, err = Wait(context.Background(), region, *res.Response.RequestId, apiName, DefaultWaitInterval)
	if err != nil {
		err = errors.WithStack(err)
	}
	return
}

// listenerPortKey 是同一 CLB 上真正互斥的端口维度：
// TCP 与 TCP_SSL 共用 TCP 端口空间，UDP 与 QUIC 共用 UDP 端口空间。
type listenerPortKey struct {
	Protocol string
	Port     int64
}

func listenerL4Protocol(protocol string) string {
	switch protocol {
	case "TCP_SSL":
		return "TCP"
	case "QUIC":
		return "UDP"
	}
	return protocol
}

// dedupeListenerTasks 在同一批请求内按物理端口去重。
//
// 不同证书（CertId）的监听器会按 listenerKey 分成不同批次，但它们争用的是
// 同一个 CLB 端口，因此去重必须在分组之前完成。重复任务单独返回错误，
// 同批其它任务继续创建，避免一条重复端口让整批监听器创建失败。
func dedupeListenerTasks(tasks []*CreateListenerTask) (unique, duplicated []*CreateListenerTask) {
	seen := make(map[listenerPortKey]struct{}, len(tasks))
	for _, task := range tasks {
		key := listenerPortKey{Protocol: listenerL4Protocol(task.Protocol), Port: task.Port}
		if _, exists := seen[key]; exists {
			duplicated = append(duplicated, task)
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, task)
	}
	return unique, duplicated
}

func startCreateListenerProccessor(concurrent int) {
	apiName := "CreateListener"
	StartBatchProccessor(concurrent, apiName, true, CreateListenerChan, func(region, lbId string, tasks []*CreateListenerTask) {
		unique, duplicated := dedupeListenerTasks(tasks)
		for _, task := range duplicated {
			clbLog.Info("drop duplicated port in batch create listener",
				"lbId", lbId, "port", task.Port, "protocol", task.Protocol)
			task.Result <- &ListenerResult{
				Err: errors.Wrapf(ErrDuplicatePortInBatch,
					"port %d/%s is duplicated in the same batch on clb %s", task.Port, task.Protocol, lbId),
			}
		}
		groupTask := make(map[listenerKey][]*CreateListenerTask)
		for _, task := range unique {
			key := listenerKey{
				Protocol:            task.Protocol,
				CertId:              task.CertId,
				ExtensiveParameters: task.ExtensiveParameters,
			}
			groupTask[key] = append(groupTask[key], task)
		}
		for lis, tasks := range groupTask {
			// 分批处理，确保每批 Ports 数量不超过 API 限制
			for len(tasks) > 0 {
				batchSize := min(len(tasks), maxPortsPerCreateListenerRequest)
				batch := tasks[:batchSize]
				tasks = tasks[batchSize:]

				listenerIds, err := doBatchCreateListener(apiName, region, lbId, lis.Protocol, lis.CertId, lis.ExtensiveParameters, batch)
				if err != nil {
					clbLog.Error(
						err, "batch create listener failed",
						"lbId", lbId,
						"protocol", lis.Protocol,
						"listenerNum", len(batch),
					)
					for _, task := range batch {
						task.Result <- &ListenerResult{
							Err: err,
						}
					}
				} else {
					for i, task := range batch {
						task.Result <- &ListenerResult{
							ListenerId: listenerIds[i],
						}
					}
				}
			}
		}
	})
}

type DescribeListenerResult struct {
	Listener *Listener
	Err      error
}

type DescribeListenerTask struct {
	Ctx        context.Context
	Region     string
	LbId       string
	ListenerId string
	Result     chan *DescribeListenerResult
}

func (t *DescribeListenerTask) GetLbId() string {
	return t.LbId
}

func (t *DescribeListenerTask) GetRegion() string {
	return t.Region
}

var DescribeListenerChan = make(chan *DescribeListenerTask, 100)

func startDescribeListenerProccessor(concurrent int) {
	apiName := "DescribeListeners"
	StartBatchProccessor(concurrent, apiName, false, DescribeListenerChan, func(region, lbId string, tasks []*DescribeListenerTask) {
		res, err := ApiCall(context.Background(), false, apiName, region, func(ctx context.Context, client *clb.Client) (req *clb.DescribeListenersRequest, res *clb.DescribeListenersResponse, err error) {
			req = clb.NewDescribeListenersRequest()
			req.LoadBalancerId = &lbId
			for _, task := range tasks {
				req.ListenerIds = append(req.ListenerIds, &task.ListenerId)
			}
			res, err = client.DescribeListenersWithContext(ctx, req)
			return
		})
		// 查询失败，所有 task 都失败，全部返回错误
		if err != nil {
			for _, task := range tasks {
				task.Result <- &DescribeListenerResult{
					Err: err,
				}
			}
			return
		}
		// 查询成功
		listeners := make(map[string]*clb.Listener)
		// 给查到结果的 task 返回 listener 信息
		for _, lis := range res.Response.Listeners {
			listeners[*lis.ListenerId] = lis
		}
		// 确保每个 task 都有返回结果（即便是空）
		for _, task := range tasks {
			if lis, ok := listeners[task.ListenerId]; ok {
				task.Result <- &DescribeListenerResult{
					Listener: convertListener(lis),
				}
			} else {
				task.Result <- &DescribeListenerResult{}
			}
		}
	})
}

type DeleteListenerTask struct {
	Ctx        context.Context
	Region     string
	LbId       string
	ListenerId string
	Result     chan error
}

func (t *DeleteListenerTask) GetLbId() string {
	return t.LbId
}

func (t *DeleteListenerTask) GetRegion() string {
	return t.Region
}

var (
	DeleteListenerChan       = make(chan *DeleteListenerTask, 100)
	ErrListenerNotFound      = errors.New("listener not found")
	ErrOtherListenerNotFound = errors.New("other listener not found")
)

func startDeleteListenerProccessor(concurrent int) {
	apiName := "DeleteLoadBalancerListeners"
	StartBatchProccessor(concurrent, apiName, true, DeleteListenerChan, func(region, lbId string, tasks []*DeleteListenerTask) {
		res, err := ApiCall(context.Background(), true, apiName, region, func(ctx context.Context, client *clb.Client) (req *clb.DeleteLoadBalancerListenersRequest, res *clb.DeleteLoadBalancerListenersResponse, err error) {
			req = clb.NewDeleteLoadBalancerListenersRequest()
			req.LoadBalancerId = &lbId
			for _, task := range tasks {
				req.ListenerIds = append(req.ListenerIds, &task.ListenerId)
			}
			res, err = client.DeleteLoadBalancerListeners(req)
			return
		})
		if err != nil {
			// 部分要删除的监听器不存在
			if strings.Contains(err.Error(), "Code=InvalidParameter") && strings.Contains(err.Error(), "some ListenerId") && strings.Contains(err.Error(), "not found") {
				for _, task := range tasks {
					if strings.Contains(err.Error(), task.ListenerId) { // 返回不存在的错误，让上层不要重试
						task.Result <- ErrListenerNotFound
					} else { // 因其它监听器不存在导致本批次监听器没有删除，需要重试
						task.Result <- ErrOtherListenerNotFound
					}
				}
			} else {
				// 其它错误，全部重试
				clbLog.V(5).Info("other bad error", "rawErr", err.Error())
				for _, task := range tasks {
					task.Result <- err
				}
			}
			return
		}
		_, err = Wait(context.Background(), region, *res.Response.RequestId, apiName, DefaultWaitInterval)
		if err != nil {
			for _, task := range tasks {
				task.Result <- err
			}
			return
		}
		for _, task := range tasks {
			task.Result <- nil
		}
	})
}
