/*
Copyright 2026 The Kruise Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package alibabacloud

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	gamev1 "github.com/openkruise/kruise-game/apis/v1alpha1"
	provideroptions "github.com/openkruise/kruise-game/cloudprovider/options"
	"github.com/openkruise/kruise-game/pkg/util"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func nlbTLSConf(ports, tcpSSL, cert string) []gamev1.NetworkConfParams {
	conf := []gamev1.NetworkConfParams{
		{Name: NlbIdsConfigName, Value: "nlb-test"},
		{Name: PortProtocolsConfigName, Value: ports},
	}
	if tcpSSL != "" {
		conf = append(conf, gamev1.NetworkConfParams{Name: TCPSSLConfigName, Value: tcpSSL})
	}
	if cert != "" {
		conf = append(conf, gamev1.NetworkConfParams{Name: CertIdConfigName, Value: cert})
	}
	return conf
}

func TestNlbTLSConfig(t *testing.T) {
	for _, tt := range []struct{ name, ports, tcpSSL, cert string }{
		{"missing certificate", "7070/TCP", "true", ""},
		{"blank certificate", "7070/TCP", "true", "  "},
		{"invalid switch", "7070/TCP", "invalid", "cert"},
		{"no TCP ports", "9090/UDP", "true", "cert"},
		{"no ports", "", "true", "cert"},
		{"duplicate port", "7070/TCP,7070/TCP", "true", "cert"},
		{"zero port", "0/TCP", "true", "cert"},
		{"port out of range", "65536/TCP", "true", "cert"},
		{"invalid port", "abc/TCP", "true", "cert"},
		{"malformed port", "7070/TCP/extra", "true", "cert"},
		{"unsupported mixed protocol", "7070/TCP,8080/HTTP", "true", "cert"},
		{"invalid mixed port", "7070/TCP,abc/TCP", "true", "cert"},
		{"reject listener protocol", "7070/TCPSSL", "true", "cert"},
		{"reject listener protocol without switch", "7070/TCPSSL", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseNlbConfig(nlbTLSConf(tt.ports, tt.tcpSSL, tt.cert)); err == nil {
				t.Fatal("expected a parameter error")
			}
			plugin := newNlbTLSTestPlugin()
			pod := nlbTLSTestPod("invalid", nlbTLSConf(tt.ports, tt.tcpSSL, tt.cert))
			if _, err := plugin.OnPodAdded(nil, pod, context.Background()); err == nil {
				t.Fatal("invalid TLS configuration was accepted on CREATE")
			}
		})
	}
	if _, err := parseNlbConfig(nlbTLSConf("7070/TCP", "true", "cert")[1:]); err == nil {
		t.Fatal("expected an error when NlbIds is missing")
	}
	legacy, err := parseNlbConfig(nlbTLSConf("7070/TCP,8080,9090/UDP", "", ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, switchValue := range []string{"", "false"} {
		disabled, err := parseNlbConfig(nlbTLSConf("7070/TCP,8080,9090/UDP", switchValue, "retained-cert"))
		if err != nil {
			t.Fatal(err)
		}
		if disabled.tcpSSL || util.GetHash(disabled.nlbConfig) != util.GetHash(legacy.nlbConfig) {
			t.Fatal("disabled TLS must ignore the retained certificate and use the legacy hash")
		}
	}
	tls, err := parseNlbConfig(nlbTLSConf("7070/TCP,8080,9090/UDP", "true", "cert"))
	if err != nil {
		t.Fatal(err)
	}
	if !tls.tcpSSL || !reflect.DeepEqual(tls.protocols, legacy.protocols) {
		t.Fatal("TLS must retain the original Service transport protocols")
	}
	if util.GetHash(tls.nlbConfig) != util.GetHash(legacy.nlbConfig) {
		t.Fatal("TLS must not change the base config hash")
	}
	changed, err := parseNlbConfig(nlbTLSConf("7070/TCP,8080,9090/UDP", "true", "new-cert"))
	if err != nil {
		t.Fatal(err)
	}
	if util.GetHash(changed.nlbConfig) != util.GetHash(tls.nlbConfig) {
		t.Fatal("certificate change must not change the base config hash")
	}
}

func newNlbTLSTestPlugin() *NlbPlugin {
	return &NlbPlugin{
		minPort: 50001, maxPort: 50020,
		cache: make(map[string]portAllocated), podAllocate: make(map[string]string),
	}
}

func nlbTLSTestPod(name string, conf []gamev1.NetworkConfParams) *corev1.Pod {
	data, _ := json.Marshal(conf)
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Annotations: map[string]string{
			gamev1.GameServerNetworkType:   NlbNetwork,
			gamev1.GameServerNetworkConf:   string(data),
			gamev1.GameServerNetworkStatus: `{"currentNetworkState":"Ready"}`,
		}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "game", Image: "example.invalid/game:test"}}},
	}
}

func TestNlbTLSDynamicPortsAndRestart(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	plugin := newNlbTLSTestPlugin()
	conf := nlbTLSConf("7070/TCP,8080,9090/UDP,7071/TCP", "true", "cert")
	parsed, err := parseNlbConfig(conf)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(map[int32]bool)
	for _, name := range []string{"game-0", "game-1"} {
		pod := nlbTLSTestPod(name, conf)
		svc, err := plugin.consSvc(parsed, pod, c, ctx)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("tcpssl:%d,tcpssl:%d,tcpssl:%d", svc.Spec.Ports[0].Port, svc.Spec.Ports[1].Port, svc.Spec.Ports[3].Port)
		if svc.Annotations[LBProtocolPortAnnotationKey] != want {
			t.Fatalf("TLS annotation = %q, want %q", svc.Annotations[LBProtocolPortAnnotationKey], want)
		}
		for i, port := range svc.Spec.Ports {
			if seen[port.Port] || port.Port < plugin.minPort || port.Port > plugin.maxPort {
				t.Fatalf("invalid or reused external port: %d", port.Port)
			}
			seen[port.Port] = true
			if port.Protocol != parsed.protocols[i] {
				t.Fatal("invalid Service transport protocol")
			}
		}
		svc.Labels[SlbIdLabelKey] = "nlb-test" // 实际集群中由 CCM 设置。
		if err := c.Create(ctx, svc); err != nil {
			t.Fatal(err)
		}
	}
	options := provideroptions.AlibabaCloudOptions{NLBOptions: provideroptions.NLBOptions{MinPort: 50001, MaxPort: 50020}}
	restarted := &NlbPlugin{}
	if err := restarted.Init(c, options, ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"game-0", "game-1"} {
		old := &corev1.Service{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, old); err != nil {
			t.Fatal(err)
		}
		rebuilt, err := restarted.consSvc(parsed, nlbTLSTestPod(name, conf), c, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(old.Spec.Ports, rebuilt.Spec.Ports) || old.Annotations[LBProtocolPortAnnotationKey] != rebuilt.Annotations[LBProtocolPortAnnotationKey] {
			t.Fatal("restart must preserve ports and TLS mapping")
		}
	}
}

// 设置 KUBEBUILDER_ASSETS 后运行，通过真实 API Server 验证 Service 更新。
func TestNlbTLSAPIUpdates(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run API Server validation")
	}
	env := &envtest.Environment{}
	config, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.NewWithWatch(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	plugin := newNlbTLSTestPlugin()
	pod := nlbTLSTestPod("game-0", nlbTLSConf("7070/TCP,8080/TCP,9090/UDP", "", ""))
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"}
	if _, err := plugin.OnPodUpdated(c, pod, ctx); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{}
	key := client.ObjectKeyFromObject(pod)
	if err := c.Get(ctx, key, svc); err != nil {
		t.Fatal(err)
	}
	ports, clusterIP, uid := append([]corev1.ServicePort(nil), svc.Spec.Ports...), svc.Spec.ClusterIP, svc.UID
	svc.Annotations["example.com/keep"] = "value"
	svc.Annotations[LBProtocolPortAnnotationKey] = "tcpssl:50000"
	svc.Annotations[LBCertIdAnnotationKey] = "manual-cert"
	svc.Labels["example.com/keep"] = "value"
	svc.Finalizers = []string{"example.com/keep"}
	if err := c.Update(ctx, svc); err != nil {
		t.Fatal(err)
	}
	// 修改非 TLS 配置时必须保留存量手工 TLS 注解。
	legacyConf := append(nlbTLSConf("7070/TCP,8080/TCP,9090/UDP", "", ""), gamev1.NetworkConfParams{Name: LBHealthCheckIntervalConfigName, Value: "20"})
	data, _ := json.Marshal(legacyConf)
	pod.Annotations[gamev1.GameServerNetworkConf] = string(data)
	if _, err := plugin.OnPodUpdated(c, pod, ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, svc); err != nil {
		t.Fatal(err)
	}
	if svc.Annotations[LBCertIdAnnotationKey] != "manual-cert" {
		t.Fatal("legacy manual TLS annotations were cleared")
	}
	for _, step := range []struct{ name, tcpSSL, cert string }{
		{"enable", "true", "cert-one"},
		{"rotate", "true", "cert-two"},
		{"disable retaining certificate", "false", "cert-two"},
		{"enable again", "true", "cert-two"},
		{"remove switch retaining certificate", "", "cert-two"},
	} {
		t.Run(step.name, func(t *testing.T) {
			data, _ := json.Marshal(nlbTLSConf("7070/TCP,8080/TCP,9090/UDP", step.tcpSSL, step.cert))
			pod.Annotations[gamev1.GameServerNetworkConf] = string(data)
			if _, err := plugin.OnPodUpdated(c, pod, ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(ctx, key, svc); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(ports, svc.Spec.Ports) || clusterIP != svc.Spec.ClusterIP || uid != svc.UID {
				t.Fatal("TLS update changed allocated Service fields")
			}
			if svc.Annotations["example.com/keep"] != "value" || svc.Labels["example.com/keep"] != "value" || len(svc.Finalizers) != 1 {
				t.Fatal("TLS update lost unrelated metadata")
			}
			if step.tcpSSL != "true" {
				for _, key := range []string{LBProtocolPortAnnotationKey, LBCertIdAnnotationKey, NlbTLSManagedAnnotationKey} {
					if _, exists := svc.Annotations[key]; exists {
						t.Fatalf("TLS annotation %s was not cleared", key)
					}
				}
			} else {
				want := fmt.Sprintf("tcpssl:%d,tcpssl:%d", ports[0].Port, ports[1].Port)
				if svc.Annotations[LBProtocolPortAnnotationKey] != want || svc.Annotations[LBCertIdAnnotationKey] != step.cert {
					t.Fatal("TLS annotations do not reflect the updated config")
				}
				// 即使配置哈希一致，也应修复注解与期望配置的差异。
				delete(svc.Annotations, LBCertIdAnnotationKey)
				if err := c.Update(ctx, svc); err != nil {
					t.Fatal(err)
				}
				if _, err := plugin.OnPodUpdated(c, pod, ctx); err != nil {
					t.Fatal(err)
				}
				if err := c.Get(ctx, key, svc); err != nil {
					t.Fatal(err)
				}
				if svc.Annotations[LBCertIdAnnotationKey] != step.cert {
					t.Fatal("certificate annotation drift was not repaired")
				}
			}
			rv := svc.ResourceVersion
			if _, err := plugin.OnPodUpdated(c, pod, ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.Get(ctx, key, svc); err != nil {
				t.Fatal(err)
			}
			if rv != svc.ResourceVersion {
				t.Fatal("unchanged config caused a redundant Service update")
			}
		})
	}
	t.Run("concurrent certificate update", func(t *testing.T) {
		data, _ := json.Marshal(nlbTLSConf("7070/TCP,8080/TCP,9090/UDP", "true", "older-cert"))
		pod.Annotations[gamev1.GameServerNetworkConf] = string(data)
		var patchErr error
		wrapped := interceptor.NewClient(c, interceptor.Funcs{Patch: func(ctx context.Context, underlying client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			// 在插件读取 Service 后、提交 Patch 前，模拟另一请求已写入新证书。
			current := &corev1.Service{}
			if err := underlying.Get(ctx, key, current); err != nil {
				return err
			}
			current.Annotations[LBProtocolPortAnnotationKey] = fmt.Sprintf("tcpssl:%d,tcpssl:%d", ports[0].Port, ports[1].Port)
			current.Annotations[LBCertIdAnnotationKey] = "newer-cert"
			current.Annotations[NlbTLSManagedAnnotationKey] = "true"
			if err := underlying.Update(ctx, current); err != nil {
				return err
			}
			patchErr = underlying.Patch(ctx, obj, patch, opts...)
			return patchErr
		}})
		if _, err := plugin.OnPodUpdated(wrapped, pod, ctx); err == nil || !apierrors.IsConflict(patchErr) {
			t.Fatalf("expected a Service version conflict, plugin error: %v, patch error: %v", err, patchErr)
		}
		if err := c.Get(ctx, key, svc); err != nil {
			t.Fatal(err)
		}
		if svc.Annotations[LBCertIdAnnotationKey] != "newer-cert" || !reflect.DeepEqual(ports, svc.Spec.Ports) {
			t.Fatal("stale TLS request overwrote the newer certificate or changed Service ports")
		}

		// 下一次使用最新配置调谐时仍可正常更新，不增加插件内部重试。
		data, _ = json.Marshal(nlbTLSConf("7070/TCP,8080/TCP,9090/UDP", "true", "latest-cert"))
		pod.Annotations[gamev1.GameServerNetworkConf] = string(data)
		if _, err := plugin.OnPodUpdated(c, pod, ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, key, svc); err != nil {
			t.Fatal(err)
		}
		if svc.Annotations[LBCertIdAnnotationKey] != "latest-cert" {
			t.Fatal("TLS update did not recover after the version conflict")
		}
	})
}

func TestNlbTLSRotationAfterDisabledServiceRestart(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	initial := newNlbTLSTestPlugin()
	pod := nlbTLSTestPod("game-disabled", nlbTLSConf("7070/TCP", "true", "cert-one"))
	pod.Labels = map[string]string{gamev1.GameServerNetworkDisabled: "true"}
	parsed, err := parseNlbConfig(nlbTLSConf("7070/TCP", "true", "cert-one"))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := initial.consSvc(parsed, pod, c, ctx)
	if err != nil {
		t.Fatal(err)
	}
	originalPort := svc.Spec.Ports[0].Port
	// 已禁用网络的存量 Service 保留原端口和负载均衡注解。
	svc.Spec.Type = corev1.ServiceTypeClusterIP
	svc.Spec.LoadBalancerClass = nil
	svc.Labels[SlbIdLabelKey] = "nlb-test"
	if err := c.Create(ctx, svc); err != nil {
		t.Fatal(err)
	}
	restarted := &NlbPlugin{}
	if err := restarted.Init(c, provideroptions.AlibabaCloudOptions{NLBOptions: provideroptions.NLBOptions{MinPort: 50001, MaxPort: 50020}}, ctx); err != nil {
		t.Fatal(err)
	}
	if _, found := restarted.podAllocate["default/game-disabled"]; found {
		t.Fatal("expected disabled Service to be absent from the restored cache")
	}
	// 重启后新分配耗尽端口池；存量 Service 的 TLS 更新仍应使用 API 对象中的端口成功完成。
	if lb, _ := restarted.allocate(ctx, nlbTLSTestPod("other-game", nil), []string{"nlb-test"}, 20); lb == "" {
		t.Fatal("failed to fill port range")
	}
	data, _ := json.Marshal(nlbTLSConf("7070/TCP", "true", "cert-two"))
	pod.Annotations[gamev1.GameServerNetworkConf] = string(data)
	if _, err := restarted.OnPodUpdated(c, pod, ctx); err != nil {
		t.Fatalf("certificate-only update unexpectedly needs free ports: %v", err)
	}
	got := &corev1.Service{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(pod), got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.Ports[0].Port != originalPort || got.Annotations[LBCertIdAnnotationKey] != "cert-two" {
		t.Fatal("certificate update did not preserve port")
	}
}

func TestNlbTLSCleanupIgnoresInvalidTLS(t *testing.T) {
	for _, tt := range []struct {
		name, fixed                                        string
		gssExists, gssDeleting, queryError, keepAllocation bool
	}{
		{name: "default Fixed"},
		{name: "Fixed false", fixed: "false"},
		{name: "Fixed true with active GSS", fixed: "true", gssExists: true, keepAllocation: true},
		{name: "Fixed true with missing GSS", fixed: "true"},
		{name: "Fixed true with deleting GSS", fixed: "true", gssExists: true, gssDeleting: true},
		{name: "Fixed true query failure", fixed: "true", queryError: true, keepAllocation: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			if err := gamev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			conf := nlbTLSConf("7070/TCP", "true", "") // 已存在的 Pod 带有错误 TLS 配置。
			if tt.fixed != "" {
				conf = append(conf, gamev1.NetworkConfParams{Name: FixedConfigName, Value: tt.fixed})
			}
			pod := nlbTLSTestPod("game-0", conf)
			pod.Labels = map[string]string{gamev1.GameServerOwnerGssKey: "game"}
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tt.gssExists {
				gss := &gamev1.GameServerSet{ObjectMeta: metav1.ObjectMeta{Name: "game", Namespace: "default"}}
				if tt.gssDeleting {
					now := metav1.Now()
					gss.DeletionTimestamp = &now
					gss.Finalizers = []string{"test/hold"}
				}
				builder = builder.WithObjects(gss)
			}
			if tt.queryError {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return fmt.Errorf("test query failure")
				}})
			}
			plugin := newNlbTLSTestPlugin()
			if lb, _ := plugin.allocate(ctx, pod, []string{"nlb-test"}, 1); lb == "" {
				t.Fatal("allocation failed")
			}
			err := plugin.OnPodDeleted(builder.Build(), pod, ctx)
			if (err != nil) != tt.queryError {
				t.Fatalf("cleanup error: %v", err)
			}
			_, retained := plugin.podAllocate["default/game-0"]
			if retained != tt.keepAllocation {
				t.Fatalf("allocation retained = %v, want %v", retained, tt.keepAllocation)
			}
		})
	}
}

func TestNlbTLSCreatePreservesLegacyValidation(t *testing.T) {
	conf := append(nlbTLSConf("7070/TCP", "", ""), gamev1.NetworkConfParams{Name: LBHealthCheckFlagConfigName, Value: "invalid"})
	plugin := newNlbTLSTestPlugin()
	if _, err := plugin.OnPodAdded(nil, nlbTLSTestPod("legacy", conf), context.Background()); err != nil {
		t.Fatalf("CREATE unexpectedly tightened legacy health-check validation: %v", err)
	}
}
