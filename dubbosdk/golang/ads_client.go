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
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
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

func (c *TripleXdsClient) dialADS() (*grpc.ClientConn, error) {
	target := normalizeADSTarget(c.config.XDSServerURI)
	var dialOpt grpc.DialOption
	if c.config.TLSEnabled && c.certManager != nil {
		dialOpt = grpc.WithTransportCredentials(credentials.NewTLS(c.certManager.TLSConfig()))
	} else {
		dialOpt = grpc.WithTransportCredentials(insecure.NewCredentials())
	}
	return grpc.NewClient(target, dialOpt)
}

func (c *TripleXdsClient) buildNode() (*core.Node, error) {
	meta, err := structpb.NewStruct(map[string]any{
		"GENERATOR": "triple",
		"NAMESPACE": c.config.Namespace,
	})
	if err != nil {
		return nil, err
	}
	return &core.Node{
		Id:       c.config.NodeID,
		Metadata: meta,
	}, nil
}

// WatchADS maintains a long-lived ADS bidirectional stream against dubbod,
// dynamically managing LDS -> RDS -> CDS -> EDS subscriptions, sending ACKs/NACKs,
// and publishing snapshots on every control-plane push until ctx is cancelled or the stream ends.
func (c *TripleXdsClient) WatchADS(ctx context.Context, listenerNames ...string) error {
	conn, err := c.dialADS()
	if err != nil {
		c.connected.Store(false)
		return fmt.Errorf("dial dubbod ADS: %w", err)
	}
	defer conn.Close()

	stream, err := discovery.NewAggregatedDiscoveryServiceClient(conn).StreamAggregatedResources(ctx)
	if err != nil {
		c.connected.Store(false)
		return fmt.Errorf("open ADS stream: %w", err)
	}
	defer func() { _ = stream.CloseSend() }()

	node, err := c.buildNode()
	if err != nil {
		return err
	}

	state := newADSStreamState(listenerNames)
	if err := stream.Send(&discovery.DiscoveryRequest{
		Node:          node,
		TypeUrl:       xdsListenerTypeURL,
		ResourceNames: listenerNames,
	}); err != nil {
		c.connected.Store(false)
		return err
	}

	for {
		resp, err := stream.Recv()
		if err != nil {
			c.connected.Store(false)
			return err
		}
		c.connected.Store(true)

		applyErr := state.apply(resp)
		ackReq := &discovery.DiscoveryRequest{
			Node:          node,
			TypeUrl:       resp.GetTypeUrl(),
			ResourceNames: state.subscribedNames(resp.GetTypeUrl()),
			VersionInfo:   state.acceptedVersion[resp.GetTypeUrl()],
			ResponseNonce: resp.GetNonce(),
		}
		if applyErr != nil {
			ackReq.ErrorDetail = &rpcstatus.Status{
				Code:    int32(codes.InvalidArgument),
				Message: applyErr.Error(),
			}
			_ = stream.Send(ackReq)
			continue
		}
		state.acceptedVersion[resp.GetTypeUrl()] = resp.GetVersionInfo()
		ackReq.VersionInfo = resp.GetVersionInfo()
		if err := stream.Send(ackReq); err != nil {
			c.connected.Store(false)
			return err
		}

		// Subscribe to newly discovered downstream resources (RDS, CDS, EDS).
		for _, sub := range state.pendingSubscriptions() {
			if err := stream.Send(&discovery.DiscoveryRequest{
				Node:          node,
				TypeUrl:       sub.typeURL,
				ResourceNames: sub.names,
				VersionInfo:   state.acceptedVersion[sub.typeURL],
			}); err != nil {
				c.connected.Store(false)
				return err
			}
		}

		c.UpdateSnapshot(state.buildSnapshot(resp.GetVersionInfo()))
	}
}

// SyncADSOnce performs a single complete LDS -> RDS -> CDS -> EDS discovery roundtrip
// against dubbod's /service.discovery.v1.AggregatedDiscoveryService/StreamAggregatedResources
// endpoint and atomically publishes the resulting XdsSnapshot.
func (c *TripleXdsClient) SyncADSOnce(ctx context.Context, listenerNames ...string) error {
	conn, err := c.dialADS()
	if err != nil {
		c.connected.Store(false)
		return fmt.Errorf("dial dubbod ADS: %w", err)
	}
	defer conn.Close()

	stream, err := discovery.NewAggregatedDiscoveryServiceClient(conn).StreamAggregatedResources(ctx)
	if err != nil {
		c.connected.Store(false)
		return fmt.Errorf("open ADS stream: %w", err)
	}
	defer func() { _ = stream.CloseSend() }()

	node, err := c.buildNode()
	if err != nil {
		return err
	}

	state := newADSStreamState(listenerNames)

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
	if err := state.apply(ldsResp); err != nil {
		return fmt.Errorf("LDS decode: %w", err)
	}
	lastVersion := ldsResp.GetVersionInfo()

	// 2. RDS
	if rdsNames := state.desiredRDSNames(); len(rdsNames) > 0 {
		rdsResp, err := sendAndRecvADS(stream, &discovery.DiscoveryRequest{
			Node:          node,
			TypeUrl:       xdsRouteTypeURL,
			ResourceNames: rdsNames,
		})
		if err != nil {
			c.connected.Store(false)
			return fmt.Errorf("RDS sync: %w", err)
		}
		if err := state.apply(rdsResp); err != nil {
			return fmt.Errorf("RDS decode: %w", err)
		}
		if rdsResp.GetVersionInfo() != "" {
			lastVersion = rdsResp.GetVersionInfo()
		}
	}

	// 3. CDS -> 4. EDS
	if cdsNames := state.desiredCDSNames(); len(cdsNames) > 0 {
		cdsResp, err := sendAndRecvADS(stream, &discovery.DiscoveryRequest{
			Node:          node,
			TypeUrl:       xdsClusterTypeURL,
			ResourceNames: cdsNames,
		})
		if err != nil {
			c.connected.Store(false)
			return fmt.Errorf("CDS sync: %w", err)
		}
		if err := state.apply(cdsResp); err != nil {
			return fmt.Errorf("CDS decode: %w", err)
		}

		if edsNames := state.desiredEDSNames(); len(edsNames) > 0 {
			edsResp, err := sendAndRecvADS(stream, &discovery.DiscoveryRequest{
				Node:          node,
				TypeUrl:       xdsEndpointTypeURL,
				ResourceNames: edsNames,
			})
			if err != nil {
				c.connected.Store(false)
				return fmt.Errorf("EDS sync: %w", err)
			}
			if err := state.apply(edsResp); err != nil {
				return fmt.Errorf("EDS decode: %w", err)
			}
			if edsResp.GetVersionInfo() != "" {
				lastVersion = edsResp.GetVersionInfo()
			}
		}
	}

	c.connected.Store(true)
	c.UpdateSnapshot(state.buildSnapshot(lastVersion))
	return nil
}

type adsSubscription struct {
	typeURL string
	names   []string
}

type adsStreamState struct {
	listenerNames   []string
	acceptedVersion map[string]string
	sentSubs        map[string]string

	inlineRoutes map[string][]RouteRule
	rdsNames     map[string]struct{}
	rdsRoutes    map[string][]RouteRule
	edsNames     map[string]struct{}
	endpoints    map[string][]Endpoint
}

func newADSStreamState(listenerNames []string) *adsStreamState {
	return &adsStreamState{
		listenerNames:   append([]string(nil), listenerNames...),
		acceptedVersion: map[string]string{},
		sentSubs:        map[string]string{},
		inlineRoutes:    map[string][]RouteRule{},
		rdsNames:        map[string]struct{}{},
		rdsRoutes:       map[string][]RouteRule{},
		edsNames:        map[string]struct{}{},
		endpoints:       map[string][]Endpoint{},
	}
}

func (s *adsStreamState) apply(resp *discovery.DiscoveryResponse) error {
	switch resp.GetTypeUrl() {
	case xdsListenerTypeURL:
		inlineRoutes := map[string][]RouteRule{}
		rdsNames := map[string]struct{}{}
		for _, anyRes := range resp.GetResources() {
			l := &listener.Listener{}
			if err := anyRes.UnmarshalTo(l); err != nil {
				return fmt.Errorf("unmarshal Listener: %w", err)
			}
			apiAny := l.GetApiListener().GetApiListener()
			if apiAny == nil {
				continue
			}
			hcm := &hcmv1.HttpConnectionManager{}
			if err := apiAny.UnmarshalTo(hcm); err != nil {
				return fmt.Errorf("unmarshal HttpConnectionManager: %w", err)
			}
			if rds := hcm.GetRds(); rds != nil && rds.GetRouteConfigName() != "" {
				rdsNames[rds.GetRouteConfigName()] = struct{}{}
			}
			if rc := hcm.GetRouteConfig(); rc != nil {
				collectRouteConfigMap(inlineRoutes, rc)
			}
		}
		s.inlineRoutes = inlineRoutes
		s.rdsNames = rdsNames
		return nil

	case xdsRouteTypeURL:
		rdsRoutes := map[string][]RouteRule{}
		for _, anyRes := range resp.GetResources() {
			rc := &route.RouteConfiguration{}
			if err := anyRes.UnmarshalTo(rc); err != nil {
				return fmt.Errorf("unmarshal RouteConfiguration: %w", err)
			}
			collectRouteConfigMap(rdsRoutes, rc)
		}
		s.rdsRoutes = rdsRoutes
		return nil

	case xdsClusterTypeURL:
		edsNames := map[string]struct{}{}
		for _, anyRes := range resp.GetResources() {
			cl := &cluster.Cluster{}
			if err := anyRes.UnmarshalTo(cl); err != nil {
				return fmt.Errorf("unmarshal Cluster: %w", err)
			}
			edsService := cl.GetEdsClusterConfig().GetServiceName()
			if edsService == "" {
				edsService = cl.GetName()
			}
			if edsService != "" {
				edsNames[edsService] = struct{}{}
			}
		}
		s.edsNames = edsNames
		return nil

	case xdsEndpointTypeURL:
		for _, anyRes := range resp.GetResources() {
			cla := &endpoint.ClusterLoadAssignment{}
			if err := anyRes.UnmarshalTo(cla); err != nil {
				return fmt.Errorf("unmarshal ClusterLoadAssignment: %w", err)
			}
			if cla.GetClusterName() != "" {
				s.endpoints[cla.GetClusterName()] = decodeCLAEndpoints(cla)
			}
		}
		return nil

	default:
		return fmt.Errorf("unsupported ADS type_url %q", resp.GetTypeUrl())
	}
}

func (s *adsStreamState) desiredRDSNames() []string {
	return sortedKeys(s.rdsNames)
}

func (s *adsStreamState) desiredCDSNames() []string {
	clusters := map[string]struct{}{}
	for _, m := range []map[string][]RouteRule{s.inlineRoutes, s.rdsRoutes} {
		for _, rules := range m {
			for _, r := range rules {
				if r.ClusterName != "" {
					clusters[r.ClusterName] = struct{}{}
				}
			}
		}
	}
	return sortedKeys(clusters)
}

func (s *adsStreamState) desiredEDSNames() []string {
	return sortedKeys(s.edsNames)
}

func (s *adsStreamState) subscribedNames(typeURL string) []string {
	switch typeURL {
	case xdsListenerTypeURL:
		return s.listenerNames
	case xdsRouteTypeURL:
		return s.desiredRDSNames()
	case xdsClusterTypeURL:
		return s.desiredCDSNames()
	case xdsEndpointTypeURL:
		return s.desiredEDSNames()
	default:
		return nil
	}
}

func (s *adsStreamState) pendingSubscriptions() []adsSubscription {
	var out []adsSubscription
	check := func(typeURL string, names []string) {
		if len(names) == 0 {
			return
		}
		key := strings.Join(names, "\x00")
		if s.sentSubs[typeURL] == key {
			return
		}
		s.sentSubs[typeURL] = key
		out = append(out, adsSubscription{typeURL: typeURL, names: names})
	}
	check(xdsRouteTypeURL, s.desiredRDSNames())
	check(xdsClusterTypeURL, s.desiredCDSNames())
	check(xdsEndpointTypeURL, s.desiredEDSNames())
	return out
}

func (s *adsStreamState) buildSnapshot(version string) *XdsSnapshot {
	snap := &XdsSnapshot{
		Version:            version,
		RoutesByDomain:     map[string][]RouteRule{},
		EndpointsByCluster: map[string][]Endpoint{},
	}
	for domain, rules := range s.inlineRoutes {
		snap.RoutesByDomain[domain] = append(snap.RoutesByDomain[domain], rules...)
	}
	for domain, rules := range s.rdsRoutes {
		snap.RoutesByDomain[domain] = append(snap.RoutesByDomain[domain], rules...)
	}
	for cl, eps := range s.endpoints {
		snap.EndpointsByCluster[cl] = append([]Endpoint(nil), eps...)
	}
	return snap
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

func collectRouteConfigMap(dst map[string][]RouteRule, rc *route.RouteConfiguration) {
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
			dst[domain] = append(dst[domain], rules...)
		}
	}
}

func decodeCLAEndpoints(cla *endpoint.ClusterLoadAssignment) []Endpoint {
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
	return eps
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
