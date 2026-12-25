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

package sdkagent

import (
	"context"
	"fmt"
	"runtime/debug"
	"sort"
	"strings"

	cluster "github.com/dubml/xds-api/cluster/v1"
	core "github.com/dubml/xds-api/core/v1"
	endpoint "github.com/dubml/xds-api/endpoint/v1"
	hcmv1 "github.com/dubml/xds-api/extensions/filters/v1/network/http_connection_manager"
	listener "github.com/dubml/xds-api/listener/v1"
	route "github.com/dubml/xds-api/route/v1"
	discovery "github.com/dubml/xds-api/service/discovery/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	xdsListenerTypeURL = "type.googleapis.com/listener.v1.Listener"
	xdsRouteTypeURL    = "type.googleapis.com/route.v1.RouteConfiguration"
	xdsClusterTypeURL  = "type.googleapis.com/cluster.v1.Cluster"
	xdsEndpointTypeURL = "type.googleapis.com/endpoint.v1.ClusterLoadAssignment"
)

// DetectDubboSDK inspects Go module build metadata and returns recognized
// Apache Dubbo / Triple xDS capabilities compiled into the process.
func DetectDubboSDK(info *debug.BuildInfo) []string {
	if info == nil {
		var ok bool
		info, ok = debug.ReadBuildInfo()
		if !ok || info == nil {
			return nil
		}
	}
	found := map[string]struct{}{}
	check := func(path string) {
		switch {
		case path == "dubbo.apache.org/dubbo-go/v3" || strings.HasPrefix(path, "dubbo.apache.org/dubbo-go/"):
			found["dubbo-go"] = struct{}{}
		case path == "github.com/dubml/xds-api" || strings.HasPrefix(path, "github.com/dubml/xds-api/"):
			found["dubml-xds-api"] = struct{}{}
		case path == "google.golang.org/grpc":
			found["grpc-go"] = struct{}{}
		}
	}
	check(info.Main.Path)
	for _, dep := range info.Deps {
		if dep != nil {
			check(dep.Path)
		}
	}
	out := make([]string, 0, len(found))
	for k := range found {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// SyncADSOnce performs a full LDS -> RDS -> CDS -> EDS discovery roundtrip
// against dubbod's /service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources
// endpoint and atomically publishes the resulting XdsSnapshot.
func (c *TripleXdsClient) SyncADSOnce(ctx context.Context, listenerNames ...string) error {
	target := normalizeADSTarget(c.config.XDSServerURI)
	var dialOpt grpc.DialOption
	if c.config.TLSEnabled && c.certManager != nil {
		dialOpt = grpc.WithTransportCredentials(credentials.NewTLS(c.certManager.TLSConfig()))
	} else {
		dialOpt = grpc.WithTransportCredentials(insecure.NewCredentials())
	}

	conn, err := grpc.NewClient(target, dialOpt)
	if err != nil {
		c.connected.Store(false)
		return fmt.Errorf("dial dubbod ADS %q: %w", target, err)
	}
	defer conn.Close()

	stream, err := discovery.NewAggregatedDiscoveryServiceClient(conn).StreamAggregatedResources(ctx)
	if err != nil {
		c.connected.Store(false)
		return fmt.Errorf("open ADS stream: %w", err)
	}
	defer func() { _ = stream.CloseSend() }()

	meta, err := structpb.NewStruct(map[string]any{
		"GENERATOR": "triple",
		"NAMESPACE": c.config.Namespace,
	})
	if err != nil {
		return err
	}
	node := &core.Node{
		Id:       c.config.NodeID,
		Metadata: meta,
	}

	// 1. LDS
	ldsResp, err := sendAndRecvADS(stream, &discovery.DiscoveryRequest{
		Node:          node,
		TypeUrl:       xdsListenerTypeURL,
		ResourceNames: listenerNames,
	})
	if err != nil {
		c.connected.Store(false)
		return fmt.Errorf("LDS sync: %w", err)
	}

	next := &XdsSnapshot{
		Version:            ldsResp.GetVersionInfo(),
		RoutesByDomain:     map[string][]RouteRule{},
		EndpointsByCluster: map[string][]Endpoint{},
	}

	routeNameSet := map[string]struct{}{}
	for _, anyRes := range ldsResp.GetResources() {
		l := &listener.Listener{}
		if err := anyRes.UnmarshalTo(l); err != nil {
			continue
		}
		apiAny := l.GetApiListener().GetApiListener()
		if apiAny == nil {
			continue
		}
		hcm := &hcmv1.HttpConnectionManager{}
		if err := apiAny.UnmarshalTo(hcm); err != nil {
			continue
		}
		if rds := hcm.GetRds(); rds != nil && rds.GetRouteConfigName() != "" {
			routeNameSet[rds.GetRouteConfigName()] = struct{}{}
		}
		if rc := hcm.GetRouteConfig(); rc != nil {
			collectRouteConfig(next, rc)
		}
	}

	// 2. RDS
	if len(routeNameSet) > 0 {
		routeNames := sortedKeys(routeNameSet)
		rdsResp, err := sendAndRecvADS(stream, &discovery.DiscoveryRequest{
			Node:          node,
			TypeUrl:       xdsRouteTypeURL,
			ResourceNames: routeNames,
		})
		if err != nil {
			c.connected.Store(false)
			return fmt.Errorf("RDS sync: %w", err)
		}
		if rdsResp.GetVersionInfo() != "" {
			next.Version = rdsResp.GetVersionInfo()
		}
		for _, anyRes := range rdsResp.GetResources() {
			rc := &route.RouteConfiguration{}
			if err := anyRes.UnmarshalTo(rc); err != nil {
				continue
			}
			collectRouteConfig(next, rc)
		}
	}

	// Collect referenced clusters from routes.
	clusterNameSet := map[string]struct{}{}
	for _, rules := range next.RoutesByDomain {
		for _, r := range rules {
			if r.ClusterName != "" {
				clusterNameSet[r.ClusterName] = struct{}{}
			}
		}
	}

	// 3. CDS -> 4. EDS
	if len(clusterNameSet) > 0 {
		clusterNames := sortedKeys(clusterNameSet)
		cdsResp, err := sendAndRecvADS(stream, &discovery.DiscoveryRequest{
			Node:          node,
			TypeUrl:       xdsClusterTypeURL,
			ResourceNames: clusterNames,
		})
		if err != nil {
			c.connected.Store(false)
			return fmt.Errorf("CDS sync: %w", err)
		}

		edsNameSet := map[string]struct{}{}
		for _, anyRes := range cdsResp.GetResources() {
			cl := &cluster.Cluster{}
			if err := anyRes.UnmarshalTo(cl); err != nil {
				continue
			}
			edsService := cl.GetEdsClusterConfig().GetServiceName()
			if edsService == "" {
				edsService = cl.GetName()
			}
			if edsService != "" {
				edsNameSet[edsService] = struct{}{}
			}
		}

		if len(edsNameSet) > 0 {
			edsNames := sortedKeys(edsNameSet)
			edsResp, err := sendAndRecvADS(stream, &discovery.DiscoveryRequest{
				Node:          node,
				TypeUrl:       xdsEndpointTypeURL,
				ResourceNames: edsNames,
			})
			if err != nil {
				c.connected.Store(false)
				return fmt.Errorf("EDS sync: %w", err)
			}
			if edsResp.GetVersionInfo() != "" {
				next.Version = edsResp.GetVersionInfo()
			}
			for _, anyRes := range edsResp.GetResources() {
				cla := &endpoint.ClusterLoadAssignment{}
				if err := anyRes.UnmarshalTo(cla); err != nil {
					continue
				}
				collectCLA(next, cla)
			}
		}
	}

	c.snapshot.Store(next)
	c.connected.Store(true)
	return nil
}

func sendAndRecvADS(
	stream discovery.AggregatedDiscoveryService_StreamAggregatedResourcesClient,
	req *discovery.DiscoveryRequest,
) (*discovery.DiscoveryResponse, error) {
	if err := stream.Send(req); err != nil {
		return nil, err
	}
	for {
		resp, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if resp.GetTypeUrl() == req.GetTypeUrl() {
			// Send ACK for the received nonce.
			_ = stream.Send(&discovery.DiscoveryRequest{
				Node:          req.Node,
				TypeUrl:       req.TypeUrl,
				ResourceNames: req.ResourceNames,
				VersionInfo:   resp.GetVersionInfo(),
				ResponseNonce: resp.GetNonce(),
			})
			return resp, nil
		}
	}
}

func collectRouteConfig(snap *XdsSnapshot, rc *route.RouteConfiguration) {
	for _, vh := range rc.GetVirtualHosts() {
		var rules []RouteRule
		for _, r := range vh.GetRoutes() {
			prefix := r.GetMatch().GetPrefix()
			if prefix == "" {
				prefix = r.GetMatch().GetPath()
			}
			if prefix == "" {
				prefix = "/"
			}
			action := r.GetRoute()
			if action == nil {
				continue
			}
			if cl := action.GetCluster(); cl != "" {
				rules = append(rules, RouteRule{
					PathPrefix:  prefix,
					ClusterName: cl,
					Weight:      100,
				})
			} else if wc := action.GetWeightedClusters(); wc != nil {
				for _, cw := range wc.GetClusters() {
					if cw.GetName() == "" {
						continue
					}
					w := int(cw.GetWeight().GetValue())
					if w <= 0 {
						w = 1
					}
					rules = append(rules, RouteRule{
						PathPrefix:  prefix,
						ClusterName: cw.GetName(),
						Weight:      w,
					})
				}
			}
		}
		for _, domain := range vh.GetDomains() {
			if domain == "" {
				continue
			}
			snap.RoutesByDomain[domain] = append(snap.RoutesByDomain[domain], rules...)
		}
	}
}

func collectCLA(snap *XdsSnapshot, cla *endpoint.ClusterLoadAssignment) {
	clusterName := cla.GetClusterName()
	if clusterName == "" {
		return
	}
	var eps []Endpoint
	for _, loc := range cla.GetEndpoints() {
		for _, lb := range loc.GetLbEndpoints() {
			sa := lb.GetEndpoint().GetAddress().GetSocketAddress()
			if sa == nil || sa.GetAddress() == "" || sa.GetPortValue() == 0 {
				continue
			}
			weight := int(lb.GetLoadBalancingWeight().GetValue())
			if weight <= 0 {
				weight = 1
			}
			healthy := lb.GetHealthStatus() == core.HealthStatus_HEALTHY || lb.GetHealthStatus() == core.HealthStatus_UNKNOWN
			eps = append(eps, Endpoint{
				Host:    sa.GetAddress(),
				Port:    int(sa.GetPortValue()),
				Weight:  weight,
				Healthy: healthy,
			})
		}
	}
	snap.EndpointsByCluster[clusterName] = eps
}

func normalizeADSTarget(raw string) string {
	trimmed := strings.TrimSpace(raw)
	trimmed = strings.TrimPrefix(trimmed, "https://")
	trimmed = strings.TrimPrefix(trimmed, "http://")
	trimmed = strings.TrimSuffix(trimmed, "/")
	return trimmed
}

func sortedKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
