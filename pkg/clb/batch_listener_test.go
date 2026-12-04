package clb

import (
	"testing"

	"github.com/pkg/errors"
)

// 同一批 CreateListener 里出现重复端口时，只保留一个任务，其余单独失败；
// TCP_SSL 与 TCP 共用端口空间，必须在按证书分组之前去重。
func TestDedupeListenerTasks(t *testing.T) {
	tasks := []*CreateListenerTask{
		{LbId: "lb-1", Port: 10000, Protocol: "TCP"},
		{LbId: "lb-1", Port: 10000, Protocol: "TCP_SSL"},
		{LbId: "lb-1", Port: 10000, Protocol: "UDP"},
		{LbId: "lb-1", Port: 10001, Protocol: "TCP"},
		{LbId: "lb-1", Port: 10002, Protocol: "QUIC"},
		{LbId: "lb-1", Port: 10002, Protocol: "UDP"},
	}
	unique, duplicated := dedupeListenerTasks(tasks)
	if len(unique) != 4 {
		t.Fatalf("expect 4 unique tasks, got %d", len(unique))
	}
	if len(duplicated) != 2 {
		t.Fatalf("expect 2 duplicated tasks, got %d", len(duplicated))
	}
	if duplicated[0] != tasks[1] {
		t.Fatalf("TCP_SSL should be treated as duplicate of TCP, got task %+v", duplicated[0])
	}
	if duplicated[1] != tasks[5] {
		t.Fatalf("QUIC should be treated as duplicate of UDP, got task %+v", duplicated[1])
	}
}

func TestIsDuplicatePortsError(t *testing.T) {
	if !IsDuplicatePortsError(errors.New("[TencentCloudSDKError] Code=InvalidParameter, Message=Dumplicate ports")) {
		t.Fatal("cloud duplicate ports error should be recognized")
	}
	if IsDuplicatePortsError(errors.New("InvalidParameter.PortCheckFailed")) {
		t.Fatal("port check failed error should not be treated as duplicate ports")
	}
}

// 批量删除监听器处理器会将「目标监听器不存在」转换为哨兵错误 ErrListenerNotFound，
// IsListenerNotFound 必须识别该哨兵错误及其包裹形态，否则上层清理逻辑会误判为临时错误并死循环。
func TestIsListenerNotFound(t *testing.T) {
	if !IsListenerNotFound(ErrListenerNotFound) {
		t.Fatal("IsListenerNotFound should recognize ErrListenerNotFound")
	}
	if !IsListenerNotFound(errors.WithStack(ErrListenerNotFound)) {
		t.Fatal("IsListenerNotFound should recognize wrapped ErrListenerNotFound")
	}
	if !IsListenerNotFound(errors.New("[TencentCloudSDKError] Code=InvalidParameter, Message=some ListenerId [lbl-1] not found")) {
		t.Fatal("IsListenerNotFound should recognize batch API not found error")
	}
	if IsListenerNotFound(ErrOtherListenerNotFound) {
		t.Fatal("ErrOtherListenerNotFound must not be treated as self listener not found")
	}
}
