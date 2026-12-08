package environment

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/zxh326/kite/pkg/cluster"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
)

//go:embed menu.json
var menuFS embed.FS

type menuSpec struct {
	URL    string          `json:"url"`
	Method string          `json:"method"`
	Body   json.RawMessage `json:"body"`
}

// syncMenus 把基线菜单同步到环境内 auth 服务（对应参考脚本的 finish-env.sh 菜单同步）。
func syncMenus(ctx context.Context, cs *cluster.ClientSet, ns string, log io.Writer) {
	raw, err := menuFS.ReadFile("menu.json")
	if err != nil {
		logf(log, "  警告: 读取菜单模板失败: %v", err)
		return
	}
	var spec menuSpec
	if err := json.Unmarshal(raw, &spec); err != nil || len(spec.Body) == 0 {
		logf(log, "  警告: 解析菜单模板失败: %v", err)
		return
	}

	podName := ""
	// 等 auth 真正 Ready（刚滚动重启时 Running 但还没起 HTTP，直接 POST 会 EOF）
	for i := 0; i < 60; i++ {
		pods, err := cs.K8sClient.ClientSet.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "app.kubernetes.io/name=auth"})
		if err == nil {
			for _, p := range pods.Items {
				if p.Status.Phase != corev1.PodRunning {
					continue
				}
				ready := true
				for _, c := range p.Status.Conditions {
					if c.Type == corev1.PodReady && c.Status != corev1.ConditionTrue {
						ready = false
					}
				}
				if ready {
					podName = p.Name
					break
				}
			}
		}
		if podName != "" {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	if podName == "" {
		logf(log, "  警告: auth Pod 未就绪，跳过菜单同步")
		return
	}

	req := cs.K8sClient.ClientSet.CoreV1().RESTClient().
		Post().Resource("pods").Namespace(ns).Name(podName).SubResource("portforward")
	roundTripper, upgrader, err := spdy.RoundTripperFor(cs.K8sClient.Configuration)
	if err != nil {
		logf(log, "  警告: 创建 port-forward 失败: %v", err)
		return
	}
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: roundTripper}, http.MethodPost, req.URL())
	stopCh := make(chan struct{})
	defer close(stopCh)
	fw, err := portforward.New(dialer, []string{"0:8000"}, stopCh, make(chan struct{}), io.Discard, io.Discard)
	if err != nil {
		logf(log, "  警告: 创建 port-forward 失败: %v", err)
		return
	}
	go func() { _ = fw.ForwardPorts() }()

	localPort := 0
	for i := 0; i < 50; i++ {
		if ports, err := fw.GetPorts(); err == nil && len(ports) > 0 {
			localPort = int(ports[0].Local)
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	if localPort == 0 {
		logf(log, "  警告: port-forward 未就绪，跳过菜单同步")
		return
	}

	u, err := url.Parse(spec.URL)
	if err != nil {
		return
	}
	target := fmt.Sprintf("http://127.0.0.1:%d%s", localPort, u.Path)
	client := &http.Client{Timeout: 30 * time.Second}
	var lastErr error
	status := 0
	// auth 刚起来时 8000 端口/路由可能还没就绪，POST 会 EOF 或 502，重试几次
	for i := 0; i < 8; i++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(spec.Body))
		if err != nil {
			return
		}
		httpReq.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(httpReq)
		if err != nil {
			lastErr = err
			status = 0
		} else {
			status = resp.StatusCode
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			lastErr = nil
			if status < 500 {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
	if lastErr != nil {
		logf(log, "  警告: 菜单同步请求失败: %v", lastErr)
		return
	}
	logf(log, "  菜单同步完成: HTTP %d", status)
}
