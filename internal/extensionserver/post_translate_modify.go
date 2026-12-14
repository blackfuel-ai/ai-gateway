// Copyright Envoy AI Gateway Authors
// SPDX-License-Identifier: Apache-2.0
// The full text of the Apache license is available in the LICENSE file at
// the root of the repo.

package extensionserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	egv1a1 "github.com/envoyproxy/gateway/api/v1alpha1"
	egextension "github.com/envoyproxy/gateway/proto/extension"
	clusterv3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	mutation_rulesv3 "github.com/envoyproxy/go-control-plane/envoy/config/common/mutation_rules/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpointv3 "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	listenerv3 "github.com/envoyproxy/go-control-plane/envoy/config/listener/v3"
	routev3 "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	header_mutationv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/header_mutation/v3"
	upstream_codecv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/upstream_codec/v3"
	httpconnectionmanagerv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/network/http_connection_manager/v3"
	httpv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/upstreams/http/v3"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gwaiev1 "sigs.k8s.io/gateway-api-inference-extension/api/v1"
	gwapiv1 "sigs.k8s.io/gateway-api/apis/v1"

	aigv1b1 "github.com/envoyproxy/ai-gateway/api/v1beta1"
	"github.com/envoyproxy/ai-gateway/internal/internalapi"
)

const (
	extProcUDSClusterName = "ai-gateway-extproc-uds"
	aiGatewayExtProcName  = "envoy.filters.http.ext_proc/aigateway"
	// aiGatewayHeaderMutationName is matched by the filter strip in maybeModifyCluster.
	aiGatewayHeaderMutationName = "envoy.filters.http.header_mutation"
	noBackendRefIndex           = -1
	// mirrorEndpointCopyFilterName is the downstream header_mutation filter isolating a mirror
	// pool EPP's endpoint selection into the mirror endpoint-picker header.
	mirrorEndpointCopyFilterName = "envoy.filters.http.header_mutation/aigateway-mirror-endpoint"
	// mirrorRankStripFilterName is the downstream header_mutation filter that removes a
	// client-sent data-parallel rank before any mirror pool EPP runs.
	mirrorRankStripFilterName = "envoy.filters.http.header_mutation/aigateway-mirror-rank-strip"

	// Metadata Envoy Gateway stamps on the resources it builds, naming the objects each came from.
	envoyGatewayMetadataNamespace    = "envoy-gateway"
	envoyGatewayMetadataResourcesKey = "resources"
)

type aiGatewayClusterName struct {
	namespace       string
	routeName       string
	ruleIndex       int
	backendRefIndex int
}

// parseAIGatewayClusterName parses the cluster names generated for AIGatewayRoute rules.
// Envoy Gateway uses a route-level cluster name unless it creates a cluster for each backend.
func parseAIGatewayClusterName(name string) (aiGatewayClusterName, error) {
	parts := strings.Split(name, "/")
	if (len(parts) != 5 && len(parts) != 7) || parts[0] != "httproute" || parts[3] != "rule" {
		return aiGatewayClusterName{}, fmt.Errorf("invalid AIGatewayRoute cluster name %q", name)
	}

	ruleIndex, err := strconv.Atoi(parts[4])
	if err != nil || ruleIndex < 0 {
		return aiGatewayClusterName{}, fmt.Errorf("invalid HTTPRoute rule index %q", parts[4])
	}

	clusterName := aiGatewayClusterName{
		namespace:       parts[1],
		routeName:       parts[2],
		ruleIndex:       ruleIndex,
		backendRefIndex: noBackendRefIndex,
	}
	if len(parts) == 5 {
		return clusterName, nil
	}
	if parts[5] != "backend" {
		return aiGatewayClusterName{}, fmt.Errorf("invalid AIGatewayRoute backend cluster name %q", name)
	}

	backendRefIndex, err := strconv.Atoi(parts[6])
	if err != nil || backendRefIndex < 0 {
		return aiGatewayClusterName{}, fmt.Errorf("invalid HTTPRoute backend index %q", parts[6])
	}
	clusterName.backendRefIndex = backendRefIndex
	return clusterName, nil
}

// hasAIGatewayClusterName reports whether a cluster name has the shape maybeModifyCluster accepts.
// Plain HTTPRoutes share it, so this is a short-circuit, not a filter.
func hasAIGatewayClusterName(cluster *clusterv3.Cluster) bool {
	_, err := parseAIGatewayClusterName(cluster.GetName())
	return err == nil
}

// PostTranslateModify allows an extension to modify the clusters and secrets in the xDS config
// after the initial translation is complete. This method is responsible for:
//
// 1. Modifying existing clusters (e.g., adding metadata, adjusting configurations)
// 2. Adding additional clusters needed for InferencePool support (EPP clusters)
// 3. Ensuring the AI Gateway external processor UDS cluster exists
//
// For InferencePool support, this method creates additional STRICT_DNS clusters that
// connect to the endpoint picker services specified in InferencePool resources.
func (s *Server) PostTranslateModify(ctx context.Context, req *egextension.PostTranslateModifyRequest) (*egextension.PostTranslateModifyResponse, error) {
	var extProcUDSExist bool

	// Resolved once per snapshot: the namespaces are the Gateway's and apply to every AI cluster.
	var metadataForwardingNamespaces []string
	if slices.ContainsFunc(req.Clusters, hasAIGatewayClusterName) {
		var nsErr error
		if metadataForwardingNamespaces, nsErr = s.metadataForwardingNamespacesForSnapshot(ctx, req.Routes); nsErr != nil {
			return nil, fmt.Errorf("failed to resolve the metadata forwarding namespaces: %w", nsErr)
		}
	}

	// Process existing clusters - may add metadata or modify configurations.
	// mirrorPoolsByRuleCluster collects, per rule cluster name
	// ("httproute/<ns>/<name>/rule/<i>"), the InferencePool a request-mirror leg of that rule
	// targets and that leg's cluster: mirror clusters carry no route metadata, so the
	// listener/vhost patching below cannot discover mirror pools the way it discovers primary
	// pools.
	mirrorPoolsByRuleCluster := make(map[string]*mirrorPoolLeg)
	for _, cluster := range req.Clusters {
		if err := s.maybeModifyCluster(ctx, cluster, metadataForwardingNamespaces, mirrorPoolsByRuleCluster); err != nil {
			return nil, fmt.Errorf("failed to modify cluster %s: %w", cluster.Name, err)
		}
		extProcUDSExist = extProcUDSExist || cluster.Name == extProcUDSClusterName
	}

	// Add external processor clusters for InferencePool backends.
	// These clusters connect to the endpoint picker services (EPP) specified in InferencePool resources.
	cs, err := buildClustersForInferencePoolEndpointPickers(req.Clusters)
	if err != nil {
		return nil, fmt.Errorf("failed to build clusters for InferencePool endpoint pickers: %w", err)
	}
	req.Clusters = append(req.Clusters, cs...)

	// Modify listeners and routes to support InferencePool backends.
	if err = s.maybeModifyListenerAndRoutes(req.Listeners, req.Routes, mirrorPoolsByRuleCluster); err != nil {
		return nil, fmt.Errorf("failed to modify listeners and routes for InferencePool support: %w", err)
	}

	// Apply the per-rule stream idle timeout to the generated routes.
	if err = s.applyStreamIdleTimeouts(ctx, req.Routes); err != nil {
		return nil, fmt.Errorf("failed to apply stream idle timeouts: %w", err)
	}

	// Ensure the AI Gateway external processor UDS cluster exists.
	// This cluster is used for communication with the AI Gateway's main external processor.
	if !extProcUDSExist {
		po := &httpv3.HttpProtocolOptions{}
		po.UpstreamProtocolOptions = &httpv3.HttpProtocolOptions_ExplicitHttpConfig_{ExplicitHttpConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig{
			ProtocolConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig_Http2ProtocolOptions{
				Http2ProtocolOptions: &corev3.Http2ProtocolOptions{
					// https://github.com/envoyproxy/gateway/blob/932b8b155fa562ae917da19b497a4370733478f1/internal/xds/translator/listener.go#L50-L53
					InitialConnectionWindowSize: wrapperspb.UInt32(1048576),
					InitialStreamWindowSize:     wrapperspb.UInt32(65536),
				},
			},
		}}
		var poAny *anypb.Any
		poAny, err = toAny(po)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal HttpProtocolOptions to Any: %w", err)
		}
		req.Clusters = append(req.Clusters, &clusterv3.Cluster{
			Name:                 extProcUDSClusterName,
			ClusterDiscoveryType: &clusterv3.Cluster_Type{Type: clusterv3.Cluster_STATIC},
			// https://github.com/envoyproxy/gateway/blob/932b8b155fa562ae917da19b497a4370733478f1/api/v1alpha1/timeout_types.go#L25
			ConnectTimeout: &durationpb.Duration{Seconds: 10},
			TypedExtensionProtocolOptions: map[string]*anypb.Any{
				"envoy.extensions.upstreams.http.v3.HttpProtocolOptions": poAny,
			},
			// Default is 32768 bytes == 32 KiB which seems small:
			// https://github.com/envoyproxy/gateway/blob/932b8b155fa562ae917da19b497a4370733478f1/internal/xds/translator/cluster.go#L49
			//
			// So, we set it to 50MBi.
			PerConnectionBufferLimitBytes: wrapperspb.UInt32(52428800),
			LoadAssignment: &endpointv3.ClusterLoadAssignment{
				ClusterName: extProcUDSClusterName,
				Endpoints: []*endpointv3.LocalityLbEndpoints{
					{
						LbEndpoints: []*endpointv3.LbEndpoint{
							{
								HostIdentifier: &endpointv3.LbEndpoint_Endpoint{
									Endpoint: &endpointv3.Endpoint{
										Address: &corev3.Address{
											Address: &corev3.Address_Pipe{
												Pipe: &corev3.Pipe{
													Path: s.udsPath,
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
		})
		s.log.Info("Added extproc-uds cluster to the list of clusters")
	}

	// Generate the resources needed to support MCP Gateway functionality.
	if err = s.maybeGenerateResourcesForMCPGateway(req); err != nil {
		return nil, fmt.Errorf("failed to generate resources for MCP Gateway: %w", err)
	}
	if err = s.insertRequestHeaderToMetadataFilters(req.Listeners); err != nil {
		return nil, fmt.Errorf("failed to insert request header metadata filter: %w", err)
	}

	// Inject rate limit filter into listener HCM filter chains, add rate limit service cluster,
	// and patch routes with rate limit actions for QuotaPolicy enforcement.
	req.Clusters, err = s.maybeInjectQuotaRateLimiting(ctx, req.Clusters, req.Listeners, req.Routes)
	if err != nil {
		return nil, fmt.Errorf("failed to inject quota rate limiting: %w", err)
	}

	response := &egextension.PostTranslateModifyResponse{Clusters: req.Clusters, Secrets: req.Secrets, Listeners: req.Listeners, Routes: req.Routes}
	return response, nil
}

// applyStreamIdleTimeouts walks the generated route configurations and sets the per-try idle
// timeout on every AIGatewayRoute route whose rule configures StreamIdleTimeout.
// Lookups are cached to avoid hitting the API server more than once per route.
func (s *Server) applyStreamIdleTimeouts(ctx context.Context, routeConfigs []*routev3.RouteConfiguration) error {
	cache := make(map[client.ObjectKey]*aigv1b1.AIGatewayRoute)
	for _, rc := range routeConfigs {
		for _, vh := range rc.VirtualHosts {
			for _, route := range vh.Routes {
				if err := s.maybeSetStreamIdleTimeout(ctx, route, cache); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// maybeSetStreamIdleTimeout sets route.retry_policy.per_try_idle_timeout from the rule's
// StreamIdleTimeout. Envoy resets the upstream stream when no bytes arrive within that
// duration, so a retry policy covering `reset` falls over to the next backend before any
// response reaches the downstream client.
func (s *Server) maybeSetStreamIdleTimeout(ctx context.Context, route *routev3.Route, cache map[client.ObjectKey]*aigv1b1.AIGatewayRoute) error {
	action := route.GetRoute()
	if action == nil {
		// Not a forwarding route (e.g. DirectResponse, Redirect).
		return nil
	}

	// Route name format: "httproute/<namespace>/<name>/rule/<index>/match/<...>".
	parts := strings.Split(route.Name, "/")
	if len(parts) < 5 || parts[0] != "httproute" || parts[3] != "rule" || parts[1] == "" || parts[2] == "" {
		return nil
	}
	ruleIndex, err := strconv.Atoi(parts[4])
	if err != nil {
		return nil
	}

	aigwRoute, err := s.retrieveAndCacheAIGatewayRoute(ctx, cache, client.ObjectKey{Namespace: parts[1], Name: parts[2]})
	if err != nil {
		return err
	}
	if aigwRoute == nil {
		// Not an AIGatewayRoute-owned route, or it was deleted during translation.
		return nil
	}

	// The list of rules in the AIGatewayRoute may have changed since this route was generated,
	// so we check the rule index is still valid before applying the timeout.
	if ruleIndex >= len(aigwRoute.Spec.Rules) {
		return nil
	}

	timeout := aigwRoute.Spec.Rules[ruleIndex].GetStreamIdleTimeout()
	if timeout <= 0 {
		return nil
	}

	if action.RetryPolicy == nil {
		action.RetryPolicy = &routev3.RetryPolicy{}
	}
	action.RetryPolicy.PerTryIdleTimeout = durationpb.New(timeout)
	return nil
}

// retrieveAndCacheAIGatewayRoute returns the AIGatewayRoute for the key and saves the result.
// If the route is not found it will be  cached as nil, so one translation pass hits the API server at most once per route.
func (s *Server) retrieveAndCacheAIGatewayRoute(ctx context.Context, cache map[client.ObjectKey]*aigv1b1.AIGatewayRoute, key client.ObjectKey) (*aigv1b1.AIGatewayRoute, error) {
	if cached, ok := cache[key]; ok {
		return cached, nil
	}
	var aigwRoute aigv1b1.AIGatewayRoute
	if err := s.k8sClient.Get(ctx, key, &aigwRoute); err != nil {
		if apierrors.IsNotFound(err) {
			cache[key] = nil
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get AIGatewayRoute %s/%s: %w", key.Namespace, key.Name, err)
	}
	cache[key] = &aigwRoute
	return &aigwRoute, nil
}

// maybeModifyCluster modifies clusters generated from AIGatewayRoute resources to add
// necessary configurations for AI Gateway functionality. This function performs several key tasks:
//
//  1. Populates cluster endpoint metadata per backend - This is a workaround until
//     https://github.com/envoyproxy/gateway/issues/5523 is resolved and endpoint-level metadata
//     is supported in external processors.
//
//  2. Inserts the upstream external processor filter for request/response processing.
//     See: https://github.com/envoyproxy/gateway/issues/5881
//
// 3. Inserts the header mutation filter for dynamic header modifications.
//
// 4. Configures special handling for InferencePool clusters (ORIGINAL_DST type).
//
// The resulting configuration is similar to the envoy.yaml files in tests/data-plane/.
// Only clusters with names matching the AIGatewayRoute pattern are modified.
func (s *Server) maybeModifyCluster(ctx context.Context, cluster *clusterv3.Cluster, metadataForwardingNamespaces []string, mirrorPoolsByRuleCluster map[string]*mirrorPoolLeg) error {
	// Envoy Gateway names mirror backend clusters
	// "httproute/<ns>/<name>/rule/<ruleIdx>-mirror-<mirrorIdx>". Mirror clusters get
	// the same ExtProc/header-mutation upstream filters as primary clusters so the
	// shadow backend honors ModelNameOverride and other per-backend transformations.
	var (
		mirrorIndex int
		isMirror    bool
	)
	nameToParse := cluster.Name
	if parts := strings.Split(cluster.Name, "/"); len(parts) >= 5 {
		if i := strings.Index(parts[4], "-mirror-"); i >= 0 {
			var convErr error
			// Envoy Gateway names mirror clusters with 1-based indexing — the
			// first mirror of rule 0 is "0-mirror-1". Convert to 0-based for
			// slice access into httpRouteRule.Mirrors.
			mirrorIndex, convErr = strconv.Atoi(parts[4][i+len("-mirror-"):])
			if convErr != nil {
				s.log.Error(convErr, "failed to parse mirror index",
					"cluster_name", cluster.Name, "rule_index", parts[4])
				return nil
			}
			mirrorIndex--
			if mirrorIndex < 0 {
				s.log.Info("mirror index below zero after 1-based conversion",
					"cluster_name", cluster.Name, "rule_index", parts[4])
				return nil
			}
			isMirror = true
			parts[4] = parts[4][:i]
			nameToParse = strings.Join(parts, "/")
		}
	}
	clusterName, err := parseAIGatewayClusterName(nameToParse)
	if err != nil {
		s.log.Info("non-ai-gateway cluster name", "cluster_name", cluster.Name, "error", err)
		return nil
	}
	httpRouteNamespace := clusterName.namespace
	httpRouteName := clusterName.routeName
	httpRouteRuleIndex := clusterName.ruleIndex

	// Check if this rule has InferencePool backends.
	pool := getInferencePoolByMetadata(cluster.Metadata)
	// Get the HTTPRoute object from the cluster name.
	var aigwRoute aigv1b1.AIGatewayRoute
	err = s.k8sClient.Get(ctx, client.ObjectKey{Namespace: httpRouteNamespace, Name: httpRouteName}, &aigwRoute)
	if err != nil {
		if apierrors.IsNotFound(err) {
			s.log.Info("Skipping non-AIGatewayRoute HTTPRoute cluster modification",
				"namespace", httpRouteNamespace, "name", httpRouteName)
			return nil
		}
		s.log.Error(err, "failed to get AIGatewayRoute object",
			"namespace", httpRouteNamespace, "name", httpRouteName)
		return err
	}

	// Get the backend from the HTTPRoute object.
	if httpRouteRuleIndex >= len(aigwRoute.Spec.Rules) {
		s.log.Info("HTTPRoute rule index out of range",
			"cluster_name", cluster.Name, "rule_index", httpRouteRuleIndex)
		return nil
	}
	httpRouteRule := &aigwRoute.Spec.Rules[httpRouteRuleIndex]
	if clusterName.backendRefIndex != noBackendRefIndex && clusterName.backendRefIndex >= len(httpRouteRule.BackendRefs) {
		s.log.Info("HTTPRoute backend index out of range",
			"cluster_name", cluster.Name, "backend_index", clusterName.backendRefIndex)
		return nil
	}

	// Only process LoadAssignment for non-InferencePool backends.
	if pool == nil {
		switch {
		case isMirror:
			if mirrorIndex >= len(httpRouteRule.Mirrors) {
				s.log.Info("mirror index out of range",
					"cluster_name", cluster.Name, "mirror_index", mirrorIndex,
					"mirrors_len", len(httpRouteRule.Mirrors))
				return nil
			}
			mirror := &httpRouteRule.Mirrors[mirrorIndex]
			mirrorBackendName := internalapi.PerRouteRuleMirrorBackendName(
				aigwRoute.Namespace, mirror.BackendRef.Name, aigwRoute.Name,
				httpRouteRuleIndex, mirrorIndex,
			)
			// Mirror clusters are always single-destination (one BackendRef per mirror entry).
			// Set cluster-level metadata unconditionally so extproc resolves the shadow
			// backend's overrides via XDSClusterMetadataBackendNamePath even when
			// LoadAssignment is nil (EDS) and endpoint-level metadata as well when present.
			setClusterMetadataBackendName(cluster, aigwRoute.Namespace, mirror.BackendRef.Name,
				aigwRoute.Name, httpRouteRuleIndex, mirrorIndex)
			// Overwrite with the mirror-specific name (setClusterMetadataBackendName uses
			// PerRouteRuleRefBackendName; we need the mirror variant).
			cluster.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace].
				Fields[internalapi.InternalMetadataBackendNameKey] = structpb.NewStringValue(mirrorBackendName)
			// Mark this cluster as a mirror leg so the cost emitter in extproc can
			// skip LLMRequestCost emission and avoid double-billing.
			cluster.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace].
				Fields[internalapi.InternalMetadataMirrorKey] = structpb.NewBoolValue(true)
			if mirror.BackendRef.IsInferencePool() {
				// A pool mirror: the HTTPRoute carries only a placeholder Service ref (Envoy
				// Gateway refuses InferencePool kinds on RequestMirror backendRefs), so the
				// pool identity is recovered here from the AIGatewayRoute spec. The cluster is
				// rewritten to ORIGINAL_DST keyed on the MIRROR endpoint-picker header: the
				// mirror pool's EPP runs first in the downstream chain and its selection is
				// isolated into that header (see maybeModifyListenerAndRoutes), so the shadow
				// clone — which inherits the finalized downstream headers — resolves this
				// cluster while a primary pool's EPP still owns the standard header.
				mirrorPool := &gwaiev1.InferencePool{}
				if err = s.k8sClient.Get(ctx, client.ObjectKey{
					Namespace: mirror.BackendRef.GetNamespace(aigwRoute.Namespace), Name: mirror.BackendRef.Name,
				}, mirrorPool); err != nil {
					s.log.Error(err, "failed to get InferencePool for mirror cluster",
						"cluster_name", cluster.Name, "pool", mirror.BackendRef.Name)
					return err
				}
				if mirrorPool.Spec.EndpointPickerRef == nil {
					// Like a primary pool without an endpoint picker (see PostClusterModify), leave
					// the cluster as Envoy Gateway generated it: there is no EPP to pick the mirror
					// destination. The controller emits no pool mirror for such a pool, so this
					// only happens while it catches up with a pool update.
					s.log.Info("mirror InferencePool has no endpoint picker, leaving the mirror cluster unmodified",
						"cluster_name", cluster.Name, "pool", mirror.BackendRef.Name)
					return nil
				}
				if err = s.handleInferencePoolMirrorCluster(cluster, mirrorPool); err != nil {
					return fmt.Errorf("failed to configure InferencePool mirror cluster %s: %w", cluster.Name, err)
				}
				// The mirror cluster is now an in-cluster ORIGINAL_DST cluster like a primary
				// pool's, so it is excluded from the forward proxy wrapping below as well.
				pool = mirrorPool
				if mirrorPoolsByRuleCluster != nil {
					ruleClusterName := fmt.Sprintf("httproute/%s/%s/rule/%d",
						aigwRoute.Namespace, httpRouteName, httpRouteRuleIndex)
					mirrorPoolsByRuleCluster[ruleClusterName] = &mirrorPoolLeg{pool: mirrorPool, cluster: cluster.Name}
				}
			}
			if cluster.LoadAssignment != nil {
				for _, endpoints := range cluster.LoadAssignment.Endpoints {
					for _, endpoint := range endpoints.LbEndpoints {
						if endpoint.Metadata == nil {
							endpoint.Metadata = &corev3.Metadata{}
						}
						if endpoint.Metadata.FilterMetadata == nil {
							endpoint.Metadata.FilterMetadata = make(map[string]*structpb.Struct)
						}
						m, ok := endpoint.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
						if !ok {
							m = &structpb.Struct{}
							endpoint.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace] = m
						}
						if m.Fields == nil {
							m.Fields = make(map[string]*structpb.Value)
						}
						m.Fields[internalapi.InternalMetadataBackendNameKey] = structpb.NewStringValue(mirrorBackendName)
						m.Fields[internalapi.InternalMetadataMirrorKey] = structpb.NewBoolValue(true)
						stampUpstreamHostMetadata(endpoint)
					}
				}
			}
		case cluster.LoadAssignment == nil:
			// LoadAssignment is nil when the cluster's endpoints are EDS-managed: delivered out of band
			// (e.g. standalone mode), not inlined at translate time. There is no LbEndpoint here, so we
			// only set the backend name on cluster-level metadata; the upstream ext_proc filter resolves
			// the backend via XDSClusterMetadataBackendNamePath.
			//
			// TODO(aws-signing): no LbEndpoint to stamp here, so an AWS backend on an EDS cluster falls
			// back to the region-based default signing host and a VPCE host is lost. See ai-gateway#902 / #950.
			s.log.Info("LoadAssignment is nil, setting cluster-level metadata", "cluster_name", cluster.Name)
			if len(httpRouteRule.BackendRefs) > 0 {
				backendRefIndex := 0
				if clusterName.backendRefIndex != noBackendRefIndex {
					backendRefIndex = clusterName.backendRefIndex
				}
				backendRef := httpRouteRule.BackendRefs[backendRefIndex]
				setClusterMetadataBackendName(cluster, aigwRoute.Namespace, backendRef.Name, aigwRoute.Name, httpRouteRuleIndex, backendRefIndex)
			}
		case clusterName.backendRefIndex != noBackendRefIndex:
			backendRef := httpRouteRule.BackendRefs[clusterName.backendRefIndex]
			for _, endpoints := range cluster.LoadAssignment.Endpoints {
				if backendRef.Priority != nil {
					endpoints.Priority = *backendRef.Priority
				}
				for _, endpoint := range endpoints.LbEndpoints {
					setEndpointMetadataBackendName(endpoint, aigwRoute.Namespace, backendRef.Name, aigwRoute.Name, httpRouteRuleIndex, clusterName.backendRefIndex)
					stampUpstreamHostMetadata(endpoint)
				}
			}
		default:
			// Populate the metadata for each endpoint in the LoadAssignment.
			var lbEndpointIndex int
			for i, backendRef := range httpRouteRule.BackendRefs {
				// The weight of 0 means this backend is disabled and is not included in the LoadAssignment by EG,
				// so we skip it here.
				if backendRef.Weight != nil && *backendRef.Weight == 0 {
					continue
				}
				// httpRouteRule.BackendRefs comes from a fresh
				// s.k8sClient.Get(&aigwRoute); cluster.LoadAssignment is
				// whatever Envoy Gateway translated for this cluster. The two
				// can be a revision apart, so the rule can carry more
				// non-zero-weight BackendRefs than the cluster has endpoint
				// groups (e.g. an AIGatewayRoute gained a BackendRef whose
				// AIServiceBackend does not resolve yet, so the generated
				// HTTPRoute - and the cluster - stay a revision behind).
				// lbEndpointIndex only increases, so once it is out of range
				// every remaining backendRef is too; stop rather than index out
				// of bounds. The rule and backendRef indices are already
				// guarded the same way earlier in this function. The unmatched
				// backend(s) get their endpoint metadata stamped on a later
				// reconcile once the counts agree.
				if lbEndpointIndex >= len(cluster.LoadAssignment.Endpoints) {
					s.log.Info("cluster LoadAssignment has fewer endpoint groups than non-zero-weight backendRefs",
						"cluster_name", cluster.Name, "backend_index", i,
						"load_assignment_endpoints", len(cluster.LoadAssignment.Endpoints))
					break
				}
				endpoints := cluster.LoadAssignment.Endpoints[lbEndpointIndex]
				lbEndpointIndex++
				name := backendRef.Name
				namespace := aigwRoute.Namespace
				if backendRef.Priority != nil {
					endpoints.Priority = *backendRef.Priority
				}
				for _, endpoint := range endpoints.LbEndpoints {
					setEndpointMetadataBackendName(endpoint, namespace, name, aigwRoute.Name, httpRouteRuleIndex, i)
					stampUpstreamHostMetadata(endpoint)
				}
			}
		}
	} else {
		// we can only specify one backend in a rule for InferencePool.
		backendRefIndex := 0
		if clusterName.backendRefIndex != noBackendRefIndex {
			backendRefIndex = clusterName.backendRefIndex
		}
		backendRef := httpRouteRule.BackendRefs[backendRefIndex]
		setClusterMetadataBackendName(cluster, aigwRoute.Namespace, backendRef.Name, aigwRoute.Name, httpRouteRuleIndex, backendRefIndex)
	}

	// Route upstream egress through a forward proxy when the owning Gateway's GatewayConfig
	// configures one. InferencePool clusters use in-cluster ORIGINAL_DST endpoints, so they are
	// excluded.
	if pool == nil {
		if err = s.maybeWrapClusterInForwardProxy(ctx, cluster, &aigwRoute); err != nil {
			return fmt.Errorf("failed to configure forward proxy for cluster %s: %w", cluster.Name, err)
		}
	}

	if cluster.TypedExtensionProtocolOptions == nil {
		cluster.TypedExtensionProtocolOptions = make(map[string]*anypb.Any)
	}
	const httpProtocolOptions = "envoy.extensions.upstreams.http.v3.HttpProtocolOptions"
	var po *httpv3.HttpProtocolOptions
	if raw, ok := cluster.TypedExtensionProtocolOptions[httpProtocolOptions]; ok {
		po = &httpv3.HttpProtocolOptions{}
		if err = raw.UnmarshalTo(po); err != nil {
			s.log.Error(err, "failed to unmarshal HttpProtocolOptions", "cluster_name", cluster.Name)
			return fmt.Errorf("failed to unmarshal HttpProtocolOptions: %w", err)
		}
	} else {
		po = &httpv3.HttpProtocolOptions{}
		po.UpstreamProtocolOptions = &httpv3.HttpProtocolOptions_ExplicitHttpConfig_{ExplicitHttpConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig{
			ProtocolConfig: &httpv3.HttpProtocolOptions_ExplicitHttpConfig_HttpProtocolOptions{},
		}}
	}

	// Envoy Gateway rebuilds HttpProtocolOptions from the IR every translation, so a cluster is
	// not expected to arrive carrying our filters. Drop them if one does, so the rebuild wins.
	po.HttpFilters = slices.DeleteFunc(po.HttpFilters, func(f *httpconnectionmanagerv3.HttpFilter) bool {
		return f.GetName() == aiGatewayExtProcName || f.GetName() == aiGatewayHeaderMutationName
	})

	extProcConfig := &extprocv3.ExternalProcessor{}
	extProcConfig.MetadataOptions = &extprocv3.MetadataOptions{
		ReceivingNamespaces: &extprocv3.MetadataOptions_MetadataNamespaces{
			Untyped: []string{aigv1b1.AIGatewayFilterMetadataNamespace},
		},
	}
	if len(metadataForwardingNamespaces) > 0 {
		extProcConfig.MetadataOptions.ForwardingNamespaces = &extprocv3.MetadataOptions_MetadataNamespaces{
			Untyped: metadataForwardingNamespaces,
		}
	}
	extProcConfig.AllowModeOverride = true
	extProcConfig.RequestAttributes = []string{
		internalapi.XDSUpstreamHostMetadataBackendNamePath,
		internalapi.XDSClusterMetadataBackendNamePath,
		internalapi.XDSUpstreamHostMetadataUpstreamHostPath,
		internalapi.XDSRouteMetadataRouteNamePath,
	}
	extProcConfig.ProcessingMode = &extprocv3.ProcessingMode{
		RequestHeaderMode: extprocv3.ProcessingMode_SEND,
		// At the upstream filter, it can access the original body in its memory, so it can perform the translation
		// as well as the authentication at the request headers. Hence, there's no need to send the request body to the extproc.
		RequestBodyMode: extprocv3.ProcessingMode_NONE,
		// Response will be handled at the router filter level so that we could avoid the shenanigans around the retry+the upstream filter.
		ResponseHeaderMode: extprocv3.ProcessingMode_SKIP,
		ResponseBodyMode:   extprocv3.ProcessingMode_NONE,
	}
	extProcConfig.MessageTimeout = durationpb.New(10 * time.Second)
	extProcConfig.GrpcService = &corev3.GrpcService{
		TargetSpecifier: &corev3.GrpcService_EnvoyGrpc_{
			EnvoyGrpc: &corev3.GrpcService_EnvoyGrpc{
				ClusterName: extProcUDSClusterName,
			},
		},
		Timeout: durationpb.New(30 * time.Second),
	}
	ecAny, err := toAny(extProcConfig)
	if err != nil {
		s.log.Error(err, "failed to marshal ExternalProcessor to Any", "cluster_name", cluster.Name)
		return fmt.Errorf("failed to marshal ExternalProcessor to Any: %w", err)
	}
	extProcFilter := &httpconnectionmanagerv3.HttpFilter{
		Name:       aiGatewayExtProcName,
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: ecAny},
	}

	hmAny, err := toAny(&header_mutationv3.HeaderMutation{
		Mutations: &header_mutationv3.Mutations{
			RequestMutations: []*mutation_rulesv3.HeaderMutation{
				{
					Action: &mutation_rulesv3.HeaderMutation_Append{
						Append: &corev3.HeaderValueOption{
							AppendAction: corev3.HeaderValueOption_ADD_IF_ABSENT,
							Header: &corev3.HeaderValue{
								Key:   "content-length",
								Value: `%DYNAMIC_METADATA(` + aigv1b1.AIGatewayFilterMetadataNamespace + `:content_length)%`,
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		s.log.Error(err, "failed to marshal HeaderMutation to Any", "cluster_name", cluster.Name)
		return fmt.Errorf("failed to marshal HeaderMutation to Any: %w", err)
	}
	headerMutFilter := &httpconnectionmanagerv3.HttpFilter{
		Name:       aiGatewayHeaderMutationName,
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: hmAny},
	}

	if len(po.HttpFilters) > 0 {
		// Insert the ext_proc filter before the last filter since the last one is always the upstream codec filter.
		last := po.HttpFilters[len(po.HttpFilters)-1]
		po.HttpFilters = po.HttpFilters[:len(po.HttpFilters)-1]
		po.HttpFilters = append(po.HttpFilters, extProcFilter, headerMutFilter, last)
	} else {
		po.HttpFilters = append(po.HttpFilters, extProcFilter, headerMutFilter)
		// We always need the upstream_code filter as a last filter.
		upstreamCodec := &httpconnectionmanagerv3.HttpFilter{}
		upstreamCodec.Name = "envoy.filters.http.upstream_codec"
		var ucAny *anypb.Any
		ucAny, err = toAny(&upstream_codecv3.UpstreamCodec{})
		if err != nil {
			s.log.Error(err, "failed to marshal UpstreamCodec to Any", "cluster_name", cluster.Name)
			return fmt.Errorf("failed to marshal UpstreamCodec to Any: %w", err)
		}
		upstreamCodec.ConfigType = &httpconnectionmanagerv3.HttpFilter_TypedConfig{
			TypedConfig: ucAny,
		}
		po.HttpFilters = append(po.HttpFilters, upstreamCodec)
	}
	poAny, err := toAny(po)
	if err != nil {
		s.log.Error(err, "failed to marshal HttpProtocolOptions to Any", "cluster_name", cluster.Name)
		return fmt.Errorf("failed to marshal HttpProtocolOptions to Any: %w", err)
	}
	cluster.TypedExtensionProtocolOptions[httpProtocolOptions] = poAny
	return nil
}

// metadataForwardingNamespacesForSnapshot returns the untyped dynamic metadata namespaces Envoy
// forwards to the external processor on this snapshot's AI traffic. The declaration is the
// Gateway's, not the routes', so it comes from the Gateways owning the snapshot; under
// mergeGateways theirs combine.
func (s *Server) metadataForwardingNamespacesForSnapshot(ctx context.Context, routes []*routev3.RouteConfiguration) ([]string, error) {
	gateways := gatewaysInSnapshot(routes)
	if len(gateways) == 0 {
		routeConfigs := make([]string, 0, len(routes))
		for _, r := range routes {
			routeConfigs = append(routeConfigs, r.GetName())
		}
		s.log.Error(nil, "cannot tell which Gateway this xDS snapshot belongs to; forwarding no dynamic metadata, so credentialOverride.fromDynamicMetadata falls back to the configured credential",
			"route_configs", routeConfigs)
		return nil, nil
	}
	var namespaces []string
	for _, key := range gateways {
		gatewayConfig, err := s.gatewayConfigForGateway(ctx, key.Name, key.Namespace)
		if err != nil {
			return nil, err
		}
		if gatewayConfig == nil || gatewayConfig.Spec.ExtProc == nil {
			continue
		}
		namespaces = append(namespaces, gatewayConfig.Spec.ExtProc.MetadataForwardingNamespaces...)
	}
	slices.Sort(namespaces)
	return slices.Compact(namespaces), nil
}

// gatewaysInSnapshot returns the Gateways owning a snapshot, without duplicates. Envoy Gateway
// records the owning Gateway on virtual hosts only; Listener and RouteConfiguration carry none.
func gatewaysInSnapshot(routes []*routev3.RouteConfiguration) []client.ObjectKey {
	var gateways []client.ObjectKey
	for _, r := range routes {
		for _, vh := range r.GetVirtualHosts() {
			eg, ok := vh.GetMetadata().GetFilterMetadata()[envoyGatewayMetadataNamespace]
			if !ok {
				continue
			}
			resources, ok := eg.GetFields()[envoyGatewayMetadataResourcesKey]
			if !ok {
				continue
			}
			for _, resource := range resources.GetListValue().GetValues() {
				fields := resource.GetStructValue().GetFields()
				if fields["kind"].GetStringValue() != "Gateway" {
					continue
				}
				key := client.ObjectKey{
					Namespace: fields["namespace"].GetStringValue(),
					Name:      fields["name"].GetStringValue(),
				}
				if key.Namespace == "" || key.Name == "" || slices.Contains(gateways, key) {
					continue
				}
				gateways = append(gateways, key)
			}
		}
	}
	return gateways
}

// gatewayConfigForGateway returns the GatewayConfig named by the Gateway's
// "aigateway.envoyproxy.io/gateway-config" annotation. It returns nil when the Gateway, the
// annotation, or the GatewayConfig is absent.
func (s *Server) gatewayConfigForGateway(ctx context.Context, gatewayName, gatewayNamespace string) (*aigv1b1.GatewayConfig, error) {
	var gateway gwapiv1.Gateway
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Name: gatewayName, Namespace: gatewayNamespace}, &gateway); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get Gateway %s/%s: %w", gatewayNamespace, gatewayName, err)
	}
	configName, ok := gateway.Annotations[gatewayConfigAnnotationKey]
	if !ok || configName == "" {
		return nil, nil
	}
	// The GatewayConfig must be in the same namespace as the Gateway.
	var gatewayConfig aigv1b1.GatewayConfig
	if err := s.k8sClient.Get(ctx, client.ObjectKey{Name: configName, Namespace: gatewayNamespace}, &gatewayConfig); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get GatewayConfig %s/%s: %w", gatewayNamespace, configName, err)
	}
	return &gatewayConfig, nil
}

// maybeModifyListenerAndRoutes modifies listeners and routes to support InferencePool backends.
// This function performs the following operations:
// 1. Identifies listeners and routes that use InferencePool backends
// 2. Adds endpoint picker (EPP) external processor filters to relevant listeners
// 3. Configures per-route filters to disable EPP processing for non-InferencePool routes
// This ensures that only routes targeting InferencePool backends go through the endpoint picker.
func (s *Server) maybeModifyListenerAndRoutes(listeners []*listenerv3.Listener, routes []*routev3.RouteConfiguration, mirrorPoolsByRuleCluster map[string]*mirrorPoolLeg) error {
	listenerNameToRouteNames := make(map[string][]string)
	listenerNameToListener := make(map[string]*listenerv3.Listener)
	for _, listener := range listeners {
		// Skips two special listeners used for stats and readiness probes created by Envoy Gateway.
		// https://github.com/envoyproxy/gateway/blob/e7c0e3430f20fd104454dc62f51b5352cde3b26a/internal/xds/bootstrap/bootstrap.yaml.tpl#L89
		// https://github.com/envoyproxy/gateway/blob/e7c0e3430f20fd104454dc62f51b5352cde3b26a/internal/xds/translator/listener_ready.go#L76
		//
		// This assumes that EG keeps the same naming convention, but even if not, the latest EG e2e test will catch any issue.
		//
		// The "normal" user-created listeners will have "${gateway obj namespace}-${gateway obj name}-..." format.
		if strings.HasPrefix(listener.Name, "envoy-gateway-proxy-stats-") || strings.HasPrefix(listener.Name, "envoy-gateway-proxy-ready-") {
			continue
		}
		listenerNameToRouteNames[listener.Name] = findListenerRouteConfigs(listener)
		listenerNameToListener[listener.Name] = listener
	}

	// inferencePoolRoutes builds a matrix of route configs and the inference pools they use.
	// Mirror pools are discovered separately: a mirror rule's vh route carries only its PRIMARY
	// pool in route metadata, so the mirror pool is looked up by the route action's cluster name
	// (the rule cluster, "httproute/<ns>/<name>/rule/<i>") in mirrorPoolsByRuleCluster.
	routeNameToRoute := make(map[string]*routev3.RouteConfiguration)
	routeNameToVHRouteNameToInferencePool := make(map[string]map[string]*gwaiev1.InferencePool)
	routeNameToVHRouteNameToMirrorPool := make(map[string]map[string]*gwaiev1.InferencePool)
	for _, routeCfg := range routes {
		routeNameToRoute[routeCfg.Name] = routeCfg
		for _, vh := range routeCfg.VirtualHosts {
			for _, route := range vh.Routes {
				if pool := getInferencePoolByMetadata(route.Metadata); pool != nil {
					if routeNameToVHRouteNameToInferencePool[routeCfg.Name] == nil {
						routeNameToVHRouteNameToInferencePool[routeCfg.Name] = make(map[string]*gwaiev1.InferencePool)
					}
					routeNameToVHRouteNameToInferencePool[routeCfg.Name][route.Name] = pool
				}
				if leg := mirrorLegForRoute(route, mirrorPoolsByRuleCluster); leg != nil {
					if routeNameToVHRouteNameToMirrorPool[routeCfg.Name] == nil {
						routeNameToVHRouteNameToMirrorPool[routeCfg.Name] = make(map[string]*gwaiev1.InferencePool)
					}
					routeNameToVHRouteNameToMirrorPool[routeCfg.Name][route.Name] = leg.pool
				}
			}
		}
	}

	// listenerToInferencePools builds a matrix of listeners and the inference pools they use.
	//
	// A single InferencePool is commonly referenced by several AIGatewayRoute rules on the
	// same listener — e.g. the version / deploymentId / servedName-catch-all rules the
	// inference chart renders all carry the same InferencePool backendRef. The endpoint
	// picker is a listener-level HTTP filter, so one per distinct pool is sufficient.
	// Appending the pool once per referencing rule yields byte-identical duplicate
	// endpoint-picker filters (their name is keyed by pool, not route), and chaining those
	// duplicate FULL_DUPLEX_STREAMED ext_proc filters exposes an Envoy race
	// (envoyproxy/envoy#43983) that delivers a premature empty end-of-stream body to a
	// downstream BUFFERED ext_proc filter — surfacing as client-facing 500s on
	// /v1/embeddings. Dedupe by pool identity (namespace/name) so exactly one endpoint
	// picker filter is emitted per pool per listener.
	listenerToInferencePools := make(map[string][]*gwaiev1.InferencePool)
	listenerToMirrorPools := make(map[string][]*gwaiev1.InferencePool)
	listenerSeenPools := make(map[string]map[string]struct{})
	listenerSeenMirrorPools := make(map[string]map[string]struct{})
	for listener, routeCfgNames := range listenerNameToRouteNames {
		for _, name := range routeCfgNames {
			if routeNameToRoute[name] == nil {
				continue
			}
			for _, pool := range routeNameToVHRouteNameToInferencePool[name] {
				if listenerToInferencePools[listener] == nil {
					listenerToInferencePools[listener] = make([]*gwaiev1.InferencePool, 0)
					listenerSeenPools[listener] = make(map[string]struct{})
				}
				poolKey := pool.GetNamespace() + "/" + pool.GetName()
				if _, seen := listenerSeenPools[listener][poolKey]; seen {
					continue
				}
				listenerSeenPools[listener][poolKey] = struct{}{}
				listenerToInferencePools[listener] = append(listenerToInferencePools[listener], pool)
			}
			for _, pool := range routeNameToVHRouteNameToMirrorPool[name] {
				if listenerToMirrorPools[listener] == nil {
					listenerToMirrorPools[listener] = make([]*gwaiev1.InferencePool, 0)
					listenerSeenMirrorPools[listener] = make(map[string]struct{})
				}
				poolKey := pool.GetNamespace() + "/" + pool.GetName()
				if _, seen := listenerSeenMirrorPools[listener][poolKey]; seen {
					continue
				}
				listenerSeenMirrorPools[listener][poolKey] = struct{}{}
				listenerToMirrorPools[listener] = append(listenerToMirrorPools[listener], pool)
			}
		}
	}

	// patch the listeners, the route configs and the virtual hosts with inference pool filters.
	// Listeners that only carry mirror pools (no primary pools) still need patching.
	patchListeners := make(map[string]struct{}, len(listenerToInferencePools)+len(listenerToMirrorPools))
	for l := range listenerToInferencePools {
		patchListeners[l] = struct{}{}
	}
	for l := range listenerToMirrorPools {
		patchListeners[l] = struct{}{}
	}
	for listener := range patchListeners {
		pools := listenerToInferencePools[listener]
		mirrorPools := listenerToMirrorPools[listener]
		s.log.Info("patching listener with inference pool filters", "listener", listener)
		s.patchListenerWithInferencePoolFilters(listenerNameToListener[listener], pools, mirrorPools)
		routeCfgNames := listenerNameToRouteNames[listener]
		for _, routeCfgName := range routeCfgNames {
			routeCfg := routeNameToRoute[routeCfgName]
			if routeCfg == nil {
				continue
			}
			for _, vh := range routeCfg.VirtualHosts {
				s.log.Info("patching virtual host with inference pool filters", "listener", listener, "virtual_host", vh.Name)
				if err := s.patchVirtualHostWithInferencePool(vh, mirrorPoolsByRuleCluster); err != nil {
					return fmt.Errorf("failed to patch virtual host %s in route config %s: %w", vh.Name, routeCfg.Name, err)
				}
			}
		}
	}

	for _, ln := range listeners {
		var enabled bool
		for _, name := range listenerNameToRouteNames[ln.Name] {
			routeCfg := routeNameToRoute[name]
			if routeCfg == nil {
				s.log.Info("skipping patching of non-existent route config", "route_config", name)
				continue
			}
			_enabled, err := s.enableRouterLevelAIGatewayExtProcOnRoute(routeCfg)
			if err != nil {
				return fmt.Errorf("failed to enable router level AI Gateway extproc on route config %s: %w", name, err)
			}
			enabled = enabled || _enabled
		}
		if enabled {
			s.log.Info("inserting AI Gateway extproc filter into listener", "listener", ln.Name)
			if err := s.insertRouterLevelAIGatewayExtProc(ln); err != nil {
				return fmt.Errorf("failed to insert AI Gateway extproc filter into listener %s: %w", ln.Name, err)
			}
		}
	}
	return nil
}

// patchListenerWithInferencePoolFilters adds the necessary HTTP filters to the listener to
// support InferencePool backends. A header_mutation filter that removes a client-sent
// data-parallel rank inserts FIRST (see buildMirrorRankStripFilter), then the mirror pools'
// filters, then one header_mutation filter that copies the mirror EPP's selection from the
// standard endpoint-picker header into the mirror header, then the primary pools' filters: the
// shadow clone is created in the router from the finalized downstream headers, so the mirror
// header must be settled before any primary EPP writes the standard header for the real upstream.
//
// Mirror pool filters are fail-open by construction (buildHTTPFilterForInferencePool): they run
// inline on the primary request stream, so their failure must never terminate it. The filter is
// keyed by pool, so a pool referenced both as a mirror leg and as a primary backendRef (the
// mirror's deployment-id-pinned probe rule) gets the fail-open filter — a probe to an empty
// pool still fails, from the unresolvable ORIGINAL_DST cluster instead of the EPP.
func (s *Server) patchListenerWithInferencePoolFilters(listener *listenerv3.Listener, inferencePools, mirrorPools []*gwaiev1.InferencePool) {
	// First, get the filter chains from the listener.
	filterChains := listener.GetFilterChains()
	defaultFC := listener.DefaultFilterChain
	if defaultFC != nil {
		filterChains = append(filterChains, defaultFC)
	}
	// The EPP filter is keyed by pool identity, so a pool referenced both as a mirror leg and
	// as a primary backendRef must yield exactly one filter — the fail-open mirror variant —
	// or the chain would carry two filters with the same name.
	mirrorPoolKeys := make(map[string]struct{}, len(mirrorPools))
	for _, pool := range mirrorPools {
		mirrorPoolKeys[pool.GetNamespace()+"/"+pool.GetName()] = struct{}{}
	}
	// Go over all of the chains, and add the endpoint picker external processor filters.
	for _, currChain := range filterChains {
		httpConManager, hcmIndex, err := findHCM(currChain)
		if err != nil {
			s.log.Error(err, "failed to find an HCM in the current chain")
			continue
		}
		var poolFilters []*httpconnectionmanagerv3.HttpFilter
		for _, pool := range mirrorPools {
			if pool.Spec.EndpointPickerRef == nil {
				// maybeModifyCluster never collects a mirror pool without an endpoint picker;
				// guard anyway since buildInferencePoolHTTPFilter dereferences it.
				s.log.Info("skipping mirror inference pool without an endpoint picker", "pool", pool.Name)
				continue
			}
			_, baIndex, searchErr := searchInferencePoolInFilterChain(pool, httpConManager.HttpFilters)
			if searchErr != nil {
				s.log.Error(searchErr, "failed to find a mirror inference pool ext proc filter")
				continue
			}
			if baIndex == -1 {
				s.log.Info("adding mirror inference pool ext proc filter", "pool", pool.Name)
				var eppExtProc *httpconnectionmanagerv3.HttpFilter
				eppExtProc, err = buildInferencePoolHTTPFilter(pool, true)
				if err != nil {
					s.log.Error(err, "failed to build mirror inference pool ext proc filter", "pool", pool.Name)
					continue
				}
				poolFilters = append(poolFilters, eppExtProc)
			}
		}
		if len(poolFilters) > 0 && !hasHTTPFilter(httpConManager.HttpFilters, mirrorRankStripFilterName) {
			stripFilter, serr := buildMirrorRankStripFilter()
			if serr != nil {
				s.log.Error(serr, "failed to build mirror rank strip filter")
			} else {
				poolFilters = append([]*httpconnectionmanagerv3.HttpFilter{stripFilter}, poolFilters...)
			}
		}
		if len(poolFilters) > 0 && !hasHTTPFilter(httpConManager.HttpFilters, mirrorEndpointCopyFilterName) {
			copyFilter, cerr := buildMirrorEndpointCopyFilter()
			if cerr != nil {
				s.log.Error(cerr, "failed to build mirror endpoint copy filter")
			} else {
				poolFilters = append(poolFilters, copyFilter)
			}
		}
		for _, pool := range inferencePools {
			if _, isMirror := mirrorPoolKeys[pool.GetNamespace()+"/"+pool.GetName()]; isMirror {
				// Already handled by the mirror loop above: the fail-open filter wins.
				continue
			}
			_, baIndex, searchErr := searchInferencePoolInFilterChain(pool, httpConManager.HttpFilters)
			if searchErr != nil {
				s.log.Error(searchErr, "failed to find an inference pool ext proc filter")
				continue
			}
			if baIndex == -1 {
				s.log.Info("adding inference pool ext proc filter", "pool", pool.Name)
				var eppExtProc *httpconnectionmanagerv3.HttpFilter
				eppExtProc, err = buildInferencePoolHTTPFilter(pool, false)
				if err != nil {
					s.log.Error(err, "failed to build inference pool ext proc filter", "pool", pool.Name)
					continue
				}
				poolFilters = append(poolFilters, eppExtProc)
			}
		}
		if len(poolFilters) != 0 {
			length := len(httpConManager.HttpFilters)
			router := httpConManager.HttpFilters[length-1]
			httpConManager.HttpFilters = httpConManager.HttpFilters[:length-1]
			httpConManager.HttpFilters = append(httpConManager.HttpFilters, poolFilters...)
			httpConManager.HttpFilters = append(httpConManager.HttpFilters, router)
		}

		// Write the updated HCM back to the filter chain.
		hcmAny, err := toAny(httpConManager)
		if err != nil {
			s.log.Error(err, "failed to marshal updated HCM to Any")
			continue
		}
		currChain.Filters[hcmIndex].ConfigType = &listenerv3.Filter_TypedConfig{TypedConfig: hcmAny}
	}
}

// patchVirtualHostWithInferencePool activates the inference pool EPP filters on the routes they
// belong to. Every EPP filter is inert by default (see buildHTTPFilterForInferencePool); a route
// activates its primary pool's EPP filter (route metadata), plus — when one of its rule's
// request-mirror legs targets a pool — that mirror pool's EPP filter, via an ExtProcPerRoute
// processing-mode override, which the ext_proc filter evaluates AFTER the aigateway extproc
// injects x-ai-eg-model and the route re-matches. Every other EPP filter is left untouched, so a
// filter whose pool was deleted, still present in a draining filter chain, stays inert instead
// of depending on a per-route entry that the current route config no longer carries.
//
// The mirror endpoint copy filter is enabled on every route, on purpose. It is safe by
// position: it sits after all mirror EPP filters and before all primary EPP filters, and on a
// route without a mirror leg nothing before it sets the standard endpoint-picker header
// (foreign mirror EPPs stay inert), so its %REQ()% append evaluates empty and is skipped while
// its remove strips any client-spoofed value. It must NOT be disabled via the generic route
// FilterConfig: Envoy evaluates that once, at filter-chain creation, against the INITIAL route
// match — which on this listener is never the real route, because every request re-matches only
// after the aigateway extproc injects the model header. A generic disable therefore removes the
// filter from every real request stream permanently and no shadow clone can ever resolve its
// ORIGINAL_DST cluster. The same constraint is why EPP filters are activated through
// ExtProcPerRoute rather than an HCM-level disabled flag.
//
// Every request-mirror policy also gets the data-parallel rank of its mirrored copy set, see
// patchMirrorPolicyRankHeaders.
func (s *Server) patchVirtualHostWithInferencePool(vh *routev3.VirtualHost, mirrorPoolsByRuleCluster map[string]*mirrorPoolLeg) error {
	for _, route := range vh.Routes {
		leg := mirrorLegForRoute(route, mirrorPoolsByRuleCluster)
		patchMirrorPolicyRankHeaders(route, leg)
		var mirrorPool *gwaiev1.InferencePool
		if leg != nil {
			mirrorPool = leg.pool
		}
		for _, pool := range []*gwaiev1.InferencePool{
			getInferencePoolByMetadata(route.Metadata),
			mirrorPool,
		} {
			if pool == nil {
				continue
			}
			overrideAny, err := toAny(buildExtProcPerRouteForInferencePool(pool))
			if err != nil {
				return fmt.Errorf("failed to marshal ExtProcPerRoute to Any: %w", err)
			}
			key := httpFilterNameForInferencePool(pool)
			s.log.Info("activating inference pool filter", "route", route.Name, "filter", key, "pool", pool.Name)
			if route.TypedPerFilterConfig == nil {
				route.TypedPerFilterConfig = make(map[string]*anypb.Any)
			}
			route.TypedPerFilterConfig[key] = overrideAny
		}
	}
	return nil
}

// mirrorPoolLeg is a rule's request-mirror leg that targets an InferencePool: the pool, and the
// mirror cluster Envoy Gateway generated for the leg ("<rule cluster>-mirror-<n>"), which is the
// cluster the route's RequestMirrorPolicy for that leg names.
type mirrorPoolLeg struct {
	pool    *gwaiev1.InferencePool
	cluster string
}

// mirrorLegForRoute resolves the InferencePool mirror leg of a route's rule, keyed by the route
// action's cluster name (the rule cluster). Weighted-cluster actions are matched on any member
// cluster.
func mirrorLegForRoute(route *routev3.Route, mirrorPoolsByRuleCluster map[string]*mirrorPoolLeg) *mirrorPoolLeg {
	if len(mirrorPoolsByRuleCluster) == 0 {
		return nil
	}
	action := route.GetRoute()
	if action == nil {
		return nil
	}
	if c := action.GetCluster(); c != "" {
		return mirrorPoolsByRuleCluster[c]
	}
	if wc := action.GetWeightedClusters(); wc != nil {
		for _, c := range wc.Clusters {
			if leg := mirrorPoolsByRuleCluster[c.Name]; leg != nil {
				return leg
			}
		}
	}
	return nil
}

// patchMirrorPolicyRankHeaders sets the data-parallel rank each mirrored copy of the route's
// requests carries. Envoy builds a mirrored copy from the request headers as they stand after
// every downstream filter, so without this the copy carries the rank the PRIMARY pool's EPP
// picked, and a mirror pod that does not run that rank rejects it. The copy is rewritten through
// the policy's own header mutations, which Envoy evaluates against the copy:
//   - the pool mirror's copy takes the rank its own EPP picked, which the mirror endpoint copy
//     filter isolated into the mirror rank header, or no rank when that EPP picked none;
//   - any other mirror's copy carries no rank: no EPP picked one for it.
//
// The mirror rank header is removed from every copy. A policy that already carries these
// mutations is left as it is.
func patchMirrorPolicyRankHeaders(route *routev3.Route, leg *mirrorPoolLeg) {
	for _, policy := range route.GetRoute().GetRequestMirrorPolicies() {
		if slices.ContainsFunc(policy.RequestHeadersMutations, func(m *mutation_rulesv3.HeaderMutation) bool {
			return m.GetRemove() == internalapi.MirrorDataParallelRankHeaderKey
		}) {
			continue
		}
		muts := []*mutation_rulesv3.HeaderMutation{
			{Action: &mutation_rulesv3.HeaderMutation_Remove{Remove: internalapi.DataParallelRankHeaderKey}},
		}
		if leg != nil && policy.GetCluster() == leg.cluster {
			muts = append(muts, &mutation_rulesv3.HeaderMutation{
				Action: &mutation_rulesv3.HeaderMutation_Append{
					Append: &corev3.HeaderValueOption{
						AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
						Header: &corev3.HeaderValue{
							Key:   internalapi.DataParallelRankHeaderKey,
							Value: `%REQ(` + internalapi.MirrorDataParallelRankHeaderKey + `)%`,
						},
					},
				},
			})
		}
		muts = append(muts, &mutation_rulesv3.HeaderMutation{
			Action: &mutation_rulesv3.HeaderMutation_Remove{Remove: internalapi.MirrorDataParallelRankHeaderKey},
		})
		policy.RequestHeadersMutations = append(policy.RequestHeadersMutations, muts...)
	}
}

// buildMirrorEndpointCopyFilter builds the downstream header_mutation filter that isolates a
// mirror pool EPP's selection: it copies the standard endpoint-picker header — which at this
// position can only hold a mirror pool's pick — into the mirror header, so the shadow clone
// resolves its ORIGINAL_DST cluster through the mirror header while a primary pool's EPP (which
// runs after this filter) overwrites the standard header for the real upstream. It moves the
// data-parallel rank header into the mirror rank header, for the mirror policy to restore on
// the shadow clone (see patchMirrorPolicyRankHeaders), and removes it from the request: a
// primary pool's EPP writes a rank only when it picks one, so a rank left in place would reach
// the primary's pod whenever its pick has none. The filter runs on every route (see
// patchVirtualHostWithInferencePool for why it is never per-route disabled): on routes without a
// mirror leg neither header is set at this position (the rank strip filter removed a client-sent
// rank), so both copies are skipped and only spoofed mirror headers get stripped.
func buildMirrorEndpointCopyFilter() (*httpconnectionmanagerv3.HttpFilter, error) {
	hmAny, err := toAny(&header_mutationv3.HeaderMutation{
		Mutations: &header_mutationv3.Mutations{
			// Mutations evaluate in order: first strip any client-supplied mirror header (a
			// forged value would otherwise survive on routes where no mirror EPP writes the
			// source header and steer the shadow clone to an arbitrary address), then copy the
			// standard endpoint-picker header — the mirror EPP's pick at this position — into
			// the mirror header. The standard header is deliberately KEPT: on a catch-all rule
			// the primary pool's EPP overwrites it right after this filter, and on a mirror's
			// deployment-id-pinned rule (where the mirror pool serves as the rule's primary and
			// no further EPP runs) it must survive for the rule cluster's ORIGINAL_DST lookup. The
			// rank header is copied the same way and then removed. On the pinned rule that leaves
			// the mirror pod without the mirror EPP's rank, and vLLM balances its own ranks.
			// Envoy adds no header when the source is absent, so a mirror EPP that picked no rank
			// yields no mirror rank.
			RequestMutations: []*mutation_rulesv3.HeaderMutation{
				{
					Action: &mutation_rulesv3.HeaderMutation_Remove{
						Remove: internalapi.MirrorEndpointPickerHeaderKey,
					},
				},
				{
					Action: &mutation_rulesv3.HeaderMutation_Append{
						Append: &corev3.HeaderValueOption{
							AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
							Header: &corev3.HeaderValue{
								Key:   internalapi.MirrorEndpointPickerHeaderKey,
								Value: `%REQ(` + internalapi.EndpointPickerHeaderKey + `)%`,
							},
						},
					},
				},
				{
					Action: &mutation_rulesv3.HeaderMutation_Remove{
						Remove: internalapi.MirrorDataParallelRankHeaderKey,
					},
				},
				{
					Action: &mutation_rulesv3.HeaderMutation_Append{
						Append: &corev3.HeaderValueOption{
							AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
							Header: &corev3.HeaderValue{
								Key:   internalapi.MirrorDataParallelRankHeaderKey,
								Value: `%REQ(` + internalapi.DataParallelRankHeaderKey + `)%`,
							},
						},
					},
				},
				{
					Action: &mutation_rulesv3.HeaderMutation_Remove{
						Remove: internalapi.DataParallelRankHeaderKey,
					},
				},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal mirror endpoint copy HeaderMutation to Any: %w", err)
	}
	return &httpconnectionmanagerv3.HttpFilter{
		Name:       mirrorEndpointCopyFilterName,
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: hmAny},
	}, nil
}

// buildMirrorRankStripFilter builds the downstream header_mutation filter that removes a
// client-sent data-parallel rank. It sits before every mirror pool EPP filter: the mirror endpoint
// copy filter after them copies whatever rank it finds into the mirror rank header, and the pool
// mirror's copy takes its rank from there, so a client rank left in place would reach a mirror
// whose EPP picked none, and a mirror pod that does not run that rank rejects the copy. Like the
// copy filter it runs on every route of the listener (see patchVirtualHostWithInferencePool for
// why it is never per-route disabled); it only removes a header no EPP has written yet.
func buildMirrorRankStripFilter() (*httpconnectionmanagerv3.HttpFilter, error) {
	hmAny, err := toAny(&header_mutationv3.HeaderMutation{
		Mutations: &header_mutationv3.Mutations{
			RequestMutations: []*mutation_rulesv3.HeaderMutation{
				{
					Action: &mutation_rulesv3.HeaderMutation_Remove{
						Remove: internalapi.DataParallelRankHeaderKey,
					},
				},
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal mirror rank strip HeaderMutation to Any: %w", err)
	}
	return &httpconnectionmanagerv3.HttpFilter{
		Name:       mirrorRankStripFilterName,
		ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: hmAny},
	}, nil
}

// hasHTTPFilter reports whether the filter chain already carries a filter with the given name.
func hasHTTPFilter(filters []*httpconnectionmanagerv3.HttpFilter, name string) bool {
	for _, f := range filters {
		if f.Name == name {
			return true
		}
	}
	return false
}

// enableRouterLevelAIGatewayExtProcOnRoute checks if the extproc filter should be enabled for routes
// that are generated by AIGateway. It modifies the route configuration to enable the extproc filter
// for those routes. It returns true if any route was modified.
func (s *Server) enableRouterLevelAIGatewayExtProcOnRoute(routeConfig *routev3.RouteConfiguration) (bool, error) {
	enabled := false
	fcAny, err := toAny(&routev3.FilterConfig{
		Config: &anypb.Any{},
	})
	if err != nil {
		return false, fmt.Errorf("failed to marshal FilterConfig to Any: %w", err)
	}

	for _, vh := range routeConfig.VirtualHosts {
		for _, route := range vh.Routes {
			aiGatewayGenerated := s.isRouteGeneratedByAIGateway(route)
			if aiGatewayGenerated {
				enabled = true
				if route.TypedPerFilterConfig == nil {
					route.TypedPerFilterConfig = make(map[string]*anypb.Any)
				}
				// Enable the extproc filter for this route.
				route.TypedPerFilterConfig[aiGatewayExtProcName] = fcAny

				routeName := routeNameFromEnvoyGatewayMetadata(route)
				if routeName == "" {
					routeName = routeNameFromRouteConfigName(routeConfig.Name)
				}
				if routeName == "" {
					routeName = route.Name
				}
				ensureRouteInternalMetadata(route).Fields[internalapi.InternalMetadataRouteNameKey] = structpb.NewStringValue(routeName)
			}
		}
	}
	return enabled, nil
}

// insertRouterLevelAIGatewayExtProcExtProc inserts the AI Gateway external processor filter into the listener's filter chains.
func (s *Server) insertRouterLevelAIGatewayExtProc(listener *listenerv3.Listener) error {
	// First, get the filter chains from the listener.
	filterChains := listener.GetFilterChains()
	defaultFC := listener.DefaultFilterChain
	if defaultFC != nil {
		filterChains = append(filterChains, defaultFC)
	}
	// Go over all of the chains, and add the endpoint picker external processor filters.
	for _, currChain := range filterChains {
		httpConManager, hcmIndex, err := findHCM(currChain)
		if hcmIndex == -1 {
			// Chains without an HCM (e.g. TCP/UDP routes) cannot host the ext_proc filter.
			s.log.Error(err, "skipping filter chain without an HTTP connection manager", "listener", listener.Name)
			continue
		}
		// Check if the extproc filter is already present.
		if !shouldAIGatewayExtProcBeInserted(httpConManager.HttpFilters) {
			return nil // The filter is already present, nothing to do.
		}
		epAny, err := toAny(&extprocv3.ExternalProcessor{
			GrpcService: &corev3.GrpcService{
				TargetSpecifier: &corev3.GrpcService_EnvoyGrpc_{
					EnvoyGrpc: &corev3.GrpcService_EnvoyGrpc{
						ClusterName: extProcUDSClusterName,
					},
				},
			},
			MetadataOptions: &extprocv3.MetadataOptions{
				ReceivingNamespaces: &extprocv3.MetadataOptions_MetadataNamespaces{
					Untyped: []string{aigv1b1.AIGatewayFilterMetadataNamespace},
				},
			},
			ProcessingMode: &extprocv3.ProcessingMode{
				RequestHeaderMode:   extprocv3.ProcessingMode_SEND,
				RequestBodyMode:     extprocv3.ProcessingMode_BUFFERED,
				RequestTrailerMode:  extprocv3.ProcessingMode_SKIP,
				ResponseHeaderMode:  extprocv3.ProcessingMode_SEND,
				ResponseBodyMode:    extprocv3.ProcessingMode_BUFFERED,
				ResponseTrailerMode: extprocv3.ProcessingMode_SKIP,
			},
			MessageTimeout:    durationpb.New(10 * time.Second),
			FailureModeAllow:  false,
			AllowModeOverride: true,
		})
		if err != nil {
			return fmt.Errorf("failed to marshal ExternalProcessor to Any: %w", err)
		}

		extProcFilter := &httpconnectionmanagerv3.HttpFilter{
			Name:       aiGatewayExtProcName,
			Disabled:   true, // Disable the filter by default, it will be enabled per route where the route is generated by AIGateway.
			ConfigType: &httpconnectionmanagerv3.HttpFilter_TypedConfig{TypedConfig: epAny},
		}

		// Insert the AI Gateway extproc filter as the first extproc filter.
		if err = insertAIGatewayExtProcFilter(httpConManager, extProcFilter); err != nil {
			return fmt.Errorf("failed to insert AI Gateway extproc filter: %w", err)
		}
		// Match the :scheme pseudo-header to the upstream transport protocol.
		httpConManager.SchemeHeaderTransformation = &corev3.SchemeHeaderTransformation{
			MatchUpstream: true,
		}
		hcAny, err := toAny(httpConManager)
		if err != nil {
			return fmt.Errorf("failed to marshal updated HCM to Any: %w", err)
		}
		// Write the updated HCM back to the filter chain.
		currChain.Filters[hcmIndex].ConfigType = &listenerv3.Filter_TypedConfig{TypedConfig: hcAny}
	}
	return nil
}

func (s *Server) isRouteGeneratedByAIGateway(route *routev3.Route) bool {
	// The route metadata should look like this:
	//
	//	filterMetadata:
	//	 envoy-gateway:
	//	   resources:
	//	   - annotations:
	//	       ai-gateway-generated: true
	//      ....
	//
	// where "ai-gateway-generated" is the annotation that indicates that the route was generated by AIGateway.
	// The below is to find it and enable the extproc filter for that route if it is found.
	if route.Metadata == nil || route.Metadata.FilterMetadata == nil {
		s.log.Info("no metadata found in the route, skipping", "route", route.Name)
		return false
	}

	eg, ok := route.Metadata.FilterMetadata["envoy-gateway"]
	if !ok {
		s.log.Info("no envoy-gateway metadata found in the route, skipping", "route", route.Name)
		return false
	}
	resources, ok := eg.Fields["resources"]
	if !ok {
		s.log.Info("no resources found in the envoy-gateway metadata, skipping", "route", route.Name)
		return false
	}
	if resources.GetListValue() == nil || len(resources.GetListValue().Values) == 0 {
		s.log.Info("no resources found in the envoy-gateway metadata, skipping", "route", route.Name)
		return false
	}

	if s.isStandAloneMode {
		// In stand-alone mode, we don't have annotations to check, so instead use the name prefix.
		for _, resource := range resources.GetListValue().Values {
			// Skips all the MCP-related resources.
			if name, ok := resource.GetStructValue().Fields["name"]; ok {
				if strings.HasPrefix(name.GetStringValue(), internalapi.MCPGeneratedResourceCommonPrefix) {
					return false
				}
			}
		}
		return true
	}

	// Walk through the resources to find the AIGateway-generated HTTPRoute annotation.
	for _, resource := range resources.GetListValue().Values {
		if resource.GetStructValue() == nil {
			s.log.Info("resource is not a struct, skipping", "route", route.Name, "resource", resource)
			continue
		}
		annotations, ok := resource.GetStructValue().Fields["annotations"]
		if !ok {
			s.log.Info("no annotations found in the resource, skipping", "route", route.Name, "resource", resource)
			continue
		}
		if annotations.GetStructValue() == nil {
			s.log.Info("annotations is not a struct, skipping", "route", route.Name, "resource", resource)
			continue
		}
		_, ok = annotations.GetStructValue().Fields[internalapi.AIGatewayGeneratedHTTPRouteAnnotation]
		if ok {
			return true
		}
	}
	return false
}

func routeNameFromRouteConfigName(routeConfigName string) string {
	// Envoy Gateway generated route config names follow:
	// httproute/<namespace>/<route_name>/rule/<index>.
	// We rely on this format for the fallback route name extraction when
	// resource metadata does not carry the route name explicitly.
	parts := strings.Split(routeConfigName, "/")
	if len(parts) >= 3 && parts[0] == "httproute" {
		return fmt.Sprintf("%s/%s", parts[1], parts[2])
	}
	return ""
}

func routeNameFromEnvoyGatewayMetadata(route *routev3.Route) string {
	if route.Metadata == nil || route.Metadata.FilterMetadata == nil {
		return ""
	}
	eg, ok := route.Metadata.FilterMetadata["envoy-gateway"]
	if !ok || eg == nil || eg.Fields == nil {
		return ""
	}
	resources, ok := eg.Fields["resources"]
	if !ok || resources.GetListValue() == nil {
		return ""
	}
	for _, resource := range resources.GetListValue().Values {
		resourceStruct := resource.GetStructValue()
		if resourceStruct == nil || resourceStruct.Fields == nil {
			continue
		}
		namespace, ok := resourceStruct.Fields["namespace"]
		if ok && namespace.GetStringValue() != "" {
			name, nameOK := resourceStruct.Fields["name"]
			if nameOK && name.GetStringValue() != "" {
				return fmt.Sprintf("%s/%s", namespace.GetStringValue(), name.GetStringValue())
			}
		}
		name, ok := resourceStruct.Fields["name"]
		if ok && name.GetStringValue() != "" {
			return name.GetStringValue()
		}
	}
	return ""
}

// endpointUpstreamHost returns the DNS hostname of the given endpoint, or "" if it has none.
//
// Envoy Gateway translates a Backend `fqdn` endpoint so that the FQDN lands in
// Endpoint.Address.SocketAddress.Address, while Endpoint.Hostname is populated only from the Backend's
// optional top-level `hostname` field (EG NewDestEndpoint takes the FQDN as `host` and bep.Hostname as
// `hostname`). So for a normal Bedrock/VPCE backend Endpoint.Hostname is empty and the resolvable name is
// the socket address. We therefore resolve in order: Endpoint.Hostname if set, otherwise the socket
// address when it is a DNS name. An IP-literal socket address is rejected — signing over an IP matches no
// AWS endpoint — so such an endpoint yields no stamp and the signer falls back to the region default.
func endpointUpstreamHost(lbEndpoint *endpointv3.LbEndpoint) string {
	endpoint := lbEndpoint.GetEndpoint()
	if endpoint == nil {
		return ""
	}
	if hostname := endpoint.GetHostname(); hostname != "" {
		return hostname
	}
	// An IP-literal socket address is rejected
	if addr := endpoint.GetAddress().GetSocketAddress().GetAddress(); addr != "" && net.ParseIP(addr) == nil {
		return addr
	}
	return ""
}

// stampUpstreamHostMetadata stamps the resolved upstream host on the endpoint's metadata at
// config-translation time, so the data plane (e.g. the AWS backend auth handler, for SigV4 signing)
// uses the real upstream endpoint instead of re-deriving it at request time. It stamps every endpoint
// with a resolvable hostname regardless of provider: unused by non-AWS backends, but harmless — unlike
// gating on an AWS-Bedrock hostname pattern, it doesn't silently drop custom/VPCE hosts that don't match
// a known AWS naming convention (e.g. bedrock.corp.internal, bedrock-runtime-fips.<region>.amazonaws.com).
func stampUpstreamHostMetadata(endpoint *endpointv3.LbEndpoint) {
	if host := endpointUpstreamHost(endpoint); host != "" {
		setEndpointMetadataUpstreamHost(endpoint, host)
	}
}

func ensureRouteInternalMetadata(route *routev3.Route) *structpb.Struct {
	if route.Metadata == nil {
		route.Metadata = &corev3.Metadata{}
	}
	if route.Metadata.FilterMetadata == nil {
		route.Metadata.FilterMetadata = make(map[string]*structpb.Struct)
	}
	m, ok := route.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	if !ok || m == nil {
		m = &structpb.Struct{}
		route.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace] = m
	}
	if m.Fields == nil {
		m.Fields = make(map[string]*structpb.Value)
	}
	return m
}

// setClusterMetadataBackendName sets the backend name on cluster-level metadata.
// This is used when endpoint-level metadata is unavailable (e.g. LoadAssignment is nil)
// or for InferencePool backends where cluster-level metadata is preferred.
func setClusterMetadataBackendName(cluster *clusterv3.Cluster, namespace, name, routeName string, routeRuleIndex, refIndex int) {
	if cluster.Metadata == nil {
		cluster.Metadata = &corev3.Metadata{}
	}
	if cluster.Metadata.FilterMetadata == nil {
		cluster.Metadata.FilterMetadata = make(map[string]*structpb.Struct)
	}
	m, ok := cluster.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	if !ok {
		m = &structpb.Struct{}
		cluster.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace] = m
	}
	if m.Fields == nil {
		m.Fields = make(map[string]*structpb.Value)
	}
	m.Fields[internalapi.InternalMetadataBackendNameKey] = structpb.NewStringValue(
		internalapi.PerRouteRuleRefBackendName(namespace, name, routeName, routeRuleIndex, refIndex),
	)
}

// ensureEndpointAIGatewayMetadata returns the AI Gateway filter-metadata struct for the endpoint,
// creating the metadata containers as needed.
func ensureEndpointAIGatewayMetadata(endpoint *endpointv3.LbEndpoint) *structpb.Struct {
	if endpoint.Metadata == nil {
		endpoint.Metadata = &corev3.Metadata{}
	}
	if endpoint.Metadata.FilterMetadata == nil {
		endpoint.Metadata.FilterMetadata = make(map[string]*structpb.Struct)
	}
	m, ok := endpoint.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace]
	if !ok {
		m = &structpb.Struct{}
		endpoint.Metadata.FilterMetadata[internalapi.InternalEndpointMetadataNamespace] = m
	}
	if m.Fields == nil {
		m.Fields = make(map[string]*structpb.Value)
	}
	return m
}

func setEndpointMetadataBackendName(endpoint *endpointv3.LbEndpoint, namespace, name, routeName string, routeRuleIndex, refIndex int) {
	ensureEndpointAIGatewayMetadata(endpoint).Fields[internalapi.InternalMetadataBackendNameKey] = structpb.NewStringValue(
		internalapi.PerRouteRuleRefBackendName(namespace, name, routeName, routeRuleIndex, refIndex),
	)
}

// setEndpointMetadataUpstreamHost stores the resolved upstream host on endpoint-level metadata so the
// upstream ext_proc filter can forward it to backend auth handlers that need it (e.g. AWS SigV4 signing).
func setEndpointMetadataUpstreamHost(endpoint *endpointv3.LbEndpoint, host string) {
	ensureEndpointAIGatewayMetadata(endpoint).Fields[internalapi.InternalMetadataUpstreamHostKey] = structpb.NewStringValue(host)
}

func shouldAIGatewayExtProcBeInserted(filters []*httpconnectionmanagerv3.HttpFilter) bool {
	for _, f := range filters {
		if f.Name == aiGatewayExtProcName {
			return false
		}
	}
	return true
}

// insertAIGatewayExtProcFilter inserts the AI Gateway extproc filter into the HTTP connection manager.
//
// The order is mostly simple: make sure that the AI Gateway extproc filter is the first extproc filter in the
// standard Envoy Gateway order. See:
// https://github.com/envoyproxy/gateway/blob/f1e6dab770fabc70d175237380eedfc1f9b1a9e5/internal/xds/translator/httpfilters.go#L93
//
// There is one exception: the HTTP buffer filter (envoy.filters.http.buffer). In Envoy Gateway's canonical
// filter order the buffer filter is placed *before* the ext_proc filters, so a user who raises the request
// buffer limit via the buffer filter (e.g. through an EnvoyPatchPolicy) expects that limit to apply to the AI
// Gateway extproc as well. The AI Gateway extproc runs with RequestBodyMode: BUFFERED, so inserting it ahead of
// the buffer filter would make it buffer the request body against the (smaller) default per-connection buffer
// limit and reject large request bodies with a 413 before the buffer filter's larger limit can take effect. To
// avoid this, when a buffer filter sits at or after the chosen insertion point we insert the AI Gateway extproc
// immediately after the last buffer filter instead. The AI Gateway extproc is then the first ext_proc filter to
// run after the buffer filter (not necessarily the first ext_proc filter overall), so a user-supplied ext_proc
// placed ahead of the buffer filter, e.g. api-key auth, still runs before it.
func insertAIGatewayExtProcFilter(mgr *httpconnectionmanagerv3.HttpConnectionManager, filter *httpconnectionmanagerv3.HttpFilter) error {
	insertIndex := -1
outer:
	for i, existingFilter := range mgr.HttpFilters { // TODO: Maybe searching backwards is faster, but not sure if it's worth the complexity.
		for _, prefix := range afterExtProcFilterPrefixes {
			if strings.HasPrefix(existingFilter.Name, prefix) {
				insertIndex = i
				break outer
			}
		}
	}
	if insertIndex == -1 {
		return errors.New("failed to find insertion point for AI Gateway extproc filter")
	}

	// Find the last buffer filter so we can insert the AI Gateway extproc after it (see the buffer-filter
	// exception in the function doc above).
	lastBufferIndex := -1
	for i, existingFilter := range mgr.HttpFilters {
		if strings.HasPrefix(existingFilter.Name, egv1a1.EnvoyFilterBuffer.String()) {
			lastBufferIndex = i
		}
	}
	// When the buffer filter sits at or after the ext_proc insertion point, insert the AI Gateway extproc
	// immediately after it instead. Behavior is unchanged when no buffer filter exists (lastBufferIndex == -1).
	if lastBufferIndex >= insertIndex {
		insertIndex = lastBufferIndex + 1
	}

	mgr.HttpFilters = append(mgr.HttpFilters, filter)
	copy(mgr.HttpFilters[insertIndex+1:], mgr.HttpFilters[insertIndex:])
	mgr.HttpFilters[insertIndex] = filter
	return nil
}

var afterExtProcFilterPrefixes = []string{
	egv1a1.EnvoyFilterExtProc.String(),
	egv1a1.EnvoyFilterWasm.String(),
	egv1a1.EnvoyFilterLua.String(),
	egv1a1.EnvoyFilterRBAC.String(),
	egv1a1.EnvoyFilterLocalRateLimit.String(),
	egv1a1.EnvoyFilterRateLimit.String(),
	egv1a1.EnvoyFilterCustomResponse.String(),
	egv1a1.EnvoyFilterCredentialInjector.String(),
	egv1a1.EnvoyFilterCompressor.String(),
	egv1a1.EnvoyFilterRouter.String(),
}

// findListenerRouteConfigs extracts route configuration names from the listener's filter chains.
func findListenerRouteConfigs(listener *listenerv3.Listener) []string {
	var names []string
	// First, get the filter chains from the listener.
	for _, filterChain := range listener.FilterChains {
		httpConManager, _, err := findHCM(filterChain)
		if err != nil {
			continue // Skip this filter chain if it doesn't have an HTTP connection manager.
		}
		rds := httpConManager.GetRds()
		if rds == nil {
			continue // Skip if no route discovery service is configured.
		}
		if rds.RouteConfigName != "" {
			names = append(names, rds.RouteConfigName)
		}
	}
	httpConManager, _, err := findHCM(listener.DefaultFilterChain)
	if err != nil {
		return names // Return names collected so far, even if default filter chain has no HCM.
	}
	rds := httpConManager.GetRds()
	if rds == nil {
		return names // Return names collected so far, even if no RDS in default filter chain.
	}
	return append(names, rds.RouteConfigName) // Add default filter chain's route config name.
}
