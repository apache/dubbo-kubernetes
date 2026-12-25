// Licensed to the Apache Software Foundation (ASF) under one or more
// contributor license agreements.  See the NOTICE file distributed with
// this work for additional information regarding copyright ownership.
// The ASF licenses this file to You under the Apache License, Version 2.0
// (the "License"); you may not use this file except in compliance with
// the License.  You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sdkagent_test

import (
	"context"
	"net"
	"runtime/debug"
	"slices"
	"testing"
	"time"

	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/bootstrap"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/config/memory"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/model"
	"github.com/apache/dubbo-kubernetes/dubbod/discovery/pkg/xds"
	sdkagent "github.com/apache/dubbo-kubernetes/dubbosdk/golang"
	"github.com/apache/dubbo-kubernetes/pkg/config/host"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh"
	"github.com/apache/dubbo-kubernetes/pkg/config/mesh/meshwatcher"
	"github.com/apache/dubbo-kubernetes/pkg/config/protocol"
	"github.com/apache/dubbo-kubernetes/pkg/config/schema/collections"
	"github.com/apache/dubbo-kubernetes/pkg/kube/krt"
	"github.com/apache/dubbo-kubernetes/pkg/security"
	"google.golang.org/grpc"
)

type testAuthenticator struct {
	identities []string
}

func (testAuthenticator) AuthenticatorType() string { return "test" }
func (a testAuthenticator) Authenticate(security.AuthContext) (*security.Caller, error) {
	return &security.Caller{Identities: a.identities}, nil
}

type staticServiceDiscovery struct {
	services []*model.Service
}

func (s staticServiceDiscovery) Services() []*model.Service { return s.services }
func (s staticServiceDiscovery) GetService(hostname host.Name) *model.Service {
	for _, svc := range s.services {
		if svc.Hostname == hostname {
			return svc
		}
	}
	return nil
}
func (s staticServiceDiscovery) GetProxyServiceTargets(*model.Proxy) []model.ServiceTarget {
	return nil
}

func TestDetectDubboSDKRecognizesDubboGoAndXdsAPI(t *testing.T) {
	info := &debug.BuildInfo{
		Main: debug.Module{Path: "example.com/order-service"},
		Deps: []*debug.Module{
			{Path: "dubbo.apache.org/dubbo-go/v3", Version: "v3.3.0"},
			{Path: "github.com/dubml/xds-api", Version: "v0.0.0"},
			{Path: "google.golang.org/grpc", Version: "v1.79.3"},
		},
	}
	caps := sdkagent.DetectDubboSDK(info)
	for _, want := range []string{"dubbo-go", "dubml-xds-api", "grpc-go"} {
		if !slices.Contains(caps, want) {
			t.Fatalf("DetectDubboSDK() = %v, missing %q", caps, want)
		}
	}
}

func TestTripleXdsClientSyncsRealDubbodADS(t *testing.T) {
	hostname := host.Name("order.shop.svc.cluster.local")
	svc := &model.Service{
		Hostname:       hostname,
		DefaultAddress: "10.96.10.20",
		Ports: model.PortList{{
			Name:     "tri",
			Port:     50051,
			Protocol: protocol.HTTP2,
		}},
		Attributes: model.ServiceAttributes{
			Name:      "order",
			Namespace: "shop",
		},
	}

	env := model.NewEnvironment()
	env.ConfigStore = memory.Make(collections.DubboGatewayAPI())
	env.ServiceDiscovery = staticServiceDiscovery{services: []*model.Service{svc}}
	env.Watcher = meshwatcher.ConfigAdapter(krt.NewStatic(&meshwatcher.MeshConfigResource{
		MeshConfig: mesh.DefaultMeshConfig(),
	}, true))
	env.Init()

	env.EndpointIndex.UpdateServiceEndpoints(model.ShardKey{}, string(hostname), "shop", []*model.DubboEndpoint{{
		Addresses:       []string{"10.244.0.18"},
		EndpointPort:    50051,
		ServicePortName: "tri",
		HealthStatus:    model.Healthy,
		LbWeight:        1,
		Namespace:       "shop",
	}}, true)

	push := model.NewPushContext()
	push.InitContext(env, nil, nil)
	env.SetPushContext(push)

	ds := xds.NewDiscoveryServer(env, nil)
	ds.Authenticators = []security.Authenticator{
		testAuthenticator{identities: []string{"spiffe://cluster.local/ns/shop/sa/caller"}},
	}
	ds.Authorize = func(*model.Proxy, []string) error { return nil }
	bootstrap.InitGenerators(ds)
	stop := make(chan struct{})
	defer close(stop)
	ds.Start(stop)
	ds.CachesSynced()

	grpcServer := grpc.NewServer()
	ds.Register(grpcServer)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()

	cfg := sdkagent.BootstrapConfig{
		XDSServerURI: lis.Addr().String(),
		NodeID:       "inherent~10.244.0.9~caller.shop~shop.svc.cluster.local",
		Namespace:    "shop",
		TrustDomain:  "cluster.local",
		TLSEnabled:   false,
	}
	client := sdkagent.NewTripleXdsClient(cfg, nil)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.SyncADSOnce(ctx, "order.shop.svc.cluster.local:50051"); err != nil {
		t.Fatalf("SyncADSOnce() failed: %v", err)
	}
	if !client.Connected() {
		t.Fatalf("client should report connected after ADS sync")
	}

	ep, ok := client.ResolveTarget("order.shop.svc.cluster.local:50051", "/org.apache.dubbo.OrderService/Create")
	if !ok {
		t.Fatalf("ResolveTarget() returned no endpoint; snapshot=%+v", client.Snapshot())
	}
	if ep.Address() != "10.244.0.18:50051" {
		t.Fatalf("resolved endpoint = %q, want 10.244.0.18:50051", ep.Address())
	}

	// Verify continuous WatchADS stream receives snapshot updates.
	watchCtx, watchCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer watchCancel()
	watchClient := sdkagent.NewTripleXdsClient(cfg, nil)
	defer watchClient.Close()
	gotEp := make(chan string, 4)
	watchClient.OnSnapshot(func(s *sdkagent.XdsSnapshot) {
		if e, ok := watchClient.ResolveTarget("order.shop.svc.cluster.local:50051", "/org.apache.dubbo.OrderService/Create"); ok {
			select {
			case gotEp <- e.Address():
			default:
			}
		}
	})
	go func() {
		_ = watchClient.WatchADS(watchCtx, "order.shop.svc.cluster.local:50051")
	}()
	select {
	case addr := <-gotEp:
		if addr != "10.244.0.18:50051" {
			t.Fatalf("WatchADS resolved = %q, want 10.244.0.18:50051", addr)
		}
	case <-watchCtx.Done():
		t.Fatalf("timed out waiting for WatchADS snapshot")
	}
}
