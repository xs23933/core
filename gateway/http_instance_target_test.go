package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	core "github.com/xs23933/core/v3"
)

func targetedHTTPFixture(t *testing.T) (*EtcdGateway, *core.Core) {
	t.Helper()
	app := core.New(core.Options{"debug": false})
	gw := &EtcdGateway{app: app, connPool: NewConnectionPool()}
	t.Cleanup(gw.connPool.Close)
	gw.storeHTTPInstances(make(map[string]*httpServiceInstances))
	gw.registerRoute(&Route{Protocol: RouteProtocolHTTP, Method: http.MethodGet, Path: "/api/targeted", ServiceName: "target-service", Enabled: true})
	return gw, app
}

func targetedHTTPRequest(app *core.Core, instance string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, "/api/targeted", nil)
	if instance != "" {
		request.Header.Set("X-Core-Instance-ID", instance)
	}
	response := httptest.NewRecorder()
	app.ServeHTTP(response, request)
	return response
}

func TestHTTPProxyTargetInstanceFollowsCurrentServiceSnapshot(t *testing.T) {
	gw, app := targetedHTTPFixture(t)
	var callsA, callsB, otherServiceCalls atomic.Int32
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { callsA.Add(1); _, _ = fmt.Fprint(w, "instance-a") }))
	t.Cleanup(serverA.Close)
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { callsB.Add(1); _, _ = fmt.Fprint(w, "instance-b") }))
	t.Cleanup(serverB.Close)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherServiceCalls.Add(1)
		_, _ = fmt.Fprint(w, "other-service")
	}))
	t.Cleanup(other.Close)
	desired := serviceSnapshot{
		"a":     {ServiceName: "target-service", InstanceID: "instance-a", HTTPAddr: serverA.URL},
		"b":     {ServiceName: "target-service", InstanceID: "instance-b", HTTPAddr: serverB.URL},
		"other": {ServiceName: "other-service", InstanceID: "other-instance", HTTPAddr: other.URL},
	}
	gw.reconcileHTTPInstances(desired)
	for range 3 {
		response := targetedHTTPRequest(app, "instance-b")
		if response.Code != http.StatusOK || response.Body.String() != "instance-b" {
			t.Fatalf("指定实例请求被轮询到其它进程: status=%d body=%q", response.Code, response.Body.String())
		}
	}
	if callsA.Load() != 0 || callsB.Load() != 3 {
		t.Fatalf("请求未固定到指定进程: a=%d b=%d", callsA.Load(), callsB.Load())
	}
	for _, target := range []string{"missing-instance", "other-instance"} {
		response := targetedHTTPRequest(app, target)
		if response.Code != http.StatusServiceUnavailable {
			t.Fatalf("不存在或跨服务实例应不可用: target=%s status=%d body=%q", target, response.Code, response.Body.String())
		}
	}
	if otherServiceCalls.Load() != 0 || callsA.Load() != 0 || callsB.Load() != 3 {
		t.Fatalf("无效目标仍调用其它实例: a=%d b=%d other=%d", callsA.Load(), callsB.Load(), otherServiceCalls.Load())
	}

	// 注册仍存在但尚未就绪时，应退出该实例选择，不能转到同服务其它进程。
	instanceB := desired["b"]
	instanceB.NotReady = true
	desired["b"] = instanceB
	gw.reconcileHTTPInstances(desired)
	if response := targetedHTTPRequest(app, "instance-b"); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("未就绪实例仍能被指定: status=%d body=%q", response.Code, response.Body.String())
	}
	instanceB.NotReady = false
	desired["b"] = instanceB
	gw.reconcileHTTPInstances(desired)
	if response := targetedHTTPRequest(app, "instance-b"); response.Code != http.StatusOK || response.Body.String() != "instance-b" {
		t.Fatalf("恢复就绪后未使用当前实例: status=%d body=%q", response.Code, response.Body.String())
	}
	delete(desired, "b")
	gw.reconcileHTTPInstances(desired)
	if response := targetedHTTPRequest(app, "instance-b"); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("已移除实例被其它进程代替: status=%d body=%q", response.Code, response.Body.String())
	}
	if callsA.Load() != 0 || callsB.Load() != 4 || otherServiceCalls.Load() != 0 {
		t.Fatalf("生命周期变化后发生目标串用: a=%d b=%d other=%d", callsA.Load(), callsB.Load(), otherServiceCalls.Load())
	}
}

func TestHTTPProxyTargetInstanceDoesNotRetryAnotherProcess(t *testing.T) {
	gw, app := targetedHTTPFixture(t)
	var liveCalls atomic.Int32
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { liveCalls.Add(1); _, _ = fmt.Fprint(w, "live") }))
	t.Cleanup(live.Close)
	if err := gw.addHTTPInstance("target-service", "a-dead", closedHTTPOrigin(t)); err != nil {
		t.Fatal(err)
	}
	if err := gw.addHTTPInstance("target-service", "b-live", live.URL); err != nil {
		t.Fatal(err)
	}
	response := targetedHTTPRequest(app, "a-dead")
	if response.Code != http.StatusBadGateway || liveCalls.Load() != 0 {
		t.Fatalf("指定不可达进程不能重试其它进程: status=%d live_calls=%d body=%q", response.Code, liveCalls.Load(), response.Body.String())
	}
	response = targetedHTTPRequest(app, "b-live")
	if response.Code != http.StatusOK || response.Body.String() != "live" || liveCalls.Load() != 1 {
		t.Fatalf("明确指定在线进程未正常代理: status=%d live_calls=%d body=%q", response.Code, liveCalls.Load(), response.Body.String())
	}
}
