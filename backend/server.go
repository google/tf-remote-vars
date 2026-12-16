package backend

import (
	"context"
	"errors"
	"log"
	"net/url"
	"path"
	"slices"

	pb "github.com/google/varlet/proto/v1"
	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)





// Server implements the VarletService gRPC server.
type Server struct {
	pb.UnimplementedVarletServiceServer
	store            Store
	clock            clockwork.Clock
	actuationManager ActuationManager
}

func newServer(store Store, clock clockwork.Clock, actuationManager ActuationManager) *Server {
	return &Server{
		store:            store,
		clock:            clock,
		actuationManager: actuationManager,
	}
}

// NewServer creates a new Server with a real clock.
func NewServer(store Store, actuationManager ActuationManager) *Server {
	return newServer(store, clockwork.NewRealClock(), actuationManager)
}

// NewServerWithClock creates a new Server with a custom clock.
func NewServerWithClock(store Store, clock clockwork.Clock, actuationManager ActuationManager) *Server {
	return newServer(store, clock, actuationManager)
}


// RegisterNamespace registers a new namespace.
func (s *Server) RegisterNamespace(ctx context.Context, req *pb.RegisterNamespaceRequest) (*pb.RegisterNamespaceResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "namespace name cannot be empty")
	}

	if req.GetWebhookDelayMinutes() < 0 {
		return nil, status.Error(codes.InvalidArgument, "webhook delay minutes cannot be negative")
	}
	if req.GetDedupDelayMinutes() < 0 {
		return nil, status.Error(codes.InvalidArgument, "dedup delay minutes cannot be negative")
	}
	if req.GetMaxDedupChanges() < 0 {
		return nil, status.Error(codes.InvalidArgument, "max dedup changes cannot be negative")
	}

	ns := &Namespace{
		Name:                req.GetName(),
		RunWebhookURL:       req.GetRunWebhookUrl(),
		WebhookDelayMinutes: req.GetWebhookDelayMinutes(),
		DedupDelayMinutes:   req.GetDedupDelayMinutes(),
		MaxDedupChanges:     req.GetMaxDedupChanges(),
	}
	if req.GetRetentionPolicy() != nil {
		ns.RetentionPolicyMinVersions = req.GetRetentionPolicy().GetMinVersions()
		ns.RetentionPolicyMaxAgeDays = req.GetRetentionPolicy().GetMaxAgeDays()
	}

	if err := s.store.RegisterNamespace(ctx, ns); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to register namespace: %v", err)
	}

	uuidStr := uuid.New().String()
	if err := s.actuationManager.StartActuation(ctx, ns.Name, uuidStr, nil); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to start actuation: %v", err)
	}

	return &pb.RegisterNamespaceResponse{
		Name: ns.Name,
	}, nil
}

func (s *Server) StartActuation(ctx context.Context, req *pb.StartActuationRequest) (*pb.StartActuationResponse, error) {
	ns := req.GetNamespace()
	if ns == "" {
		return nil, status.Error(codes.InvalidArgument, "namespace cannot be empty")
	}

	uuidStr := req.GetActuationUuid()
	if uuidStr == "" {
		uuidStr = uuid.New().String()
	}

	if err := s.actuationManager.StartActuation(ctx, ns, uuidStr, req.GetParentActuationUuids()); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to start actuation: %v", err)
	}

	return &pb.StartActuationResponse{}, nil
}

// GetActuationTrace retrieves the recursive lineage trace of an actuation.
func (s *Server) GetActuationTrace(ctx context.Context, req *pb.GetActuationTraceRequest) (*pb.GetActuationTraceResponse, error) {
	uuidStr := req.GetActuationUuid()
	if uuidStr == "" {
		return nil, status.Error(codes.InvalidArgument, "actuation_uuid cannot be empty")
	}

	nodes, edges, err := s.store.GetActuationTrace(ctx, uuidStr)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "actuation trace not found for UUID %s", uuidStr)
		}
		return nil, status.Errorf(codes.Internal, "failed to retrieve actuation trace: %v", err)
	}

	protoNodes := make([]*pb.TraceNode, len(nodes))
	for i, n := range nodes {
		protoNodes[i] = &pb.TraceNode{
			Uuid:      n.UUID,
			Namespace: n.Namespace,
			Source:    n.Source,
			Status:    string(n.Status),
			Timestamp: n.CreatedAt.Unix(),
		}
	}

	protoEdges := make([]*pb.TraceEdge, len(edges))
	for i, e := range edges {
		protoEdges[i] = &pb.TraceEdge{
			ChildUuid:     e.ChildUUID,
			ParentUuid:    e.ParentUUID,
			VariableNames: e.VariableNames,
		}
	}

	return &pb.GetActuationTraceResponse{
		Nodes: protoNodes,
		Edges: protoEdges,
	}, nil
}

// RegisterCompletionHook registers a new webhook callback URL for completions.
func (s *Server) RegisterCompletionHook(ctx context.Context, req *pb.RegisterCompletionHookRequest) (*pb.RegisterCompletionHookResponse, error) {
	urlStr := req.GetUrl()
	if urlStr == "" {
		return nil, status.Error(codes.InvalidArgument, "url cannot be empty")
	}

	// Simple URL validation
	if _, err := url.ParseRequestURI(urlStr); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid URL format: %v", err)
	}

	if err := s.store.RegisterCompletionHook(ctx, urlStr); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to register hook: %v", err)
	}
	return &pb.RegisterCompletionHookResponse{}, nil
}

// DeregisterCompletionHook removes a registered callback URL.
func (s *Server) DeregisterCompletionHook(ctx context.Context, req *pb.DeregisterCompletionHookRequest) (*pb.DeregisterCompletionHookResponse, error) {
	urlStr := req.GetUrl()
	if urlStr == "" {
		return nil, status.Error(codes.InvalidArgument, "url cannot be empty")
	}

	if err := s.store.DeregisterCompletionHook(ctx, urlStr); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to deregister hook: %v", err)
	}
	return &pb.DeregisterCompletionHookResponse{}, nil
}

// ListCompletionHooks returns all registered callback URLs.
func (s *Server) ListCompletionHooks(ctx context.Context, req *pb.ListCompletionHooksRequest) (*pb.ListCompletionHooksResponse, error) {
	urls, err := s.store.ListCompletionHooks(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to list hooks: %v", err)
	}
	return &pb.ListCompletionHooksResponse{Urls: urls}, nil
}


// GetNamespace retrieves a namespace.
func (s *Server) GetNamespace(ctx context.Context, req *pb.GetNamespaceRequest) (*pb.GetNamespaceResponse, error) {
	if req.GetName() == "" {
		return nil, status.Error(codes.InvalidArgument, "namespace name cannot be empty")
	}

	ns, err := s.store.GetNamespace(ctx, req.GetName())
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "namespace %q not found", req.GetName())
		}
		return nil, status.Errorf(codes.Internal, "failed to get namespace: %v", err)
	}

	resp := &pb.GetNamespaceResponse{
		Name:                ns.Name,
		AllowedConsumers:    ns.AllowedConsumers,
		RunWebhookUrl:       ns.RunWebhookURL,
		WebhookDelayMinutes: ns.WebhookDelayMinutes,
		DedupDelayMinutes:   ns.DedupDelayMinutes,
		MaxDedupChanges:     ns.MaxDedupChanges,
	}
	if ns.RetentionPolicyMinVersions > 0 || ns.RetentionPolicyMaxAgeDays > 0 {
		resp.RetentionPolicy = &pb.RetentionPolicy{
			MinVersions: ns.RetentionPolicyMinVersions,
			MaxAgeDays:  ns.RetentionPolicyMaxAgeDays,
		}
	}

	return resp, nil
}

// PutVariable stores a new variable version.
func (s *Server) PutVariable(ctx context.Context, req *pb.PutVariableRequest) (*pb.PutVariableResponse, error) {
	nsName := req.GetNamespace()
	varName := req.GetName()
	if nsName == "" {
		return nil, status.Error(codes.InvalidArgument, "namespace cannot be empty")
	}
	if varName == "" {
		return nil, status.Error(codes.InvalidArgument, "name cannot be empty")
	}
	if req.GetValue() == nil {
		return nil, status.Error(codes.InvalidArgument, "value cannot be nil")
	}

	latest, err := s.store.GetLatestVariable(ctx, nsName, varName)
	isNotFound := errors.Is(err, ErrNotFound)
	if err != nil && !isNotFound {
		return nil, status.Errorf(codes.Internal, "failed to get latest variable: %v", err)
	}

	newValueBytes, err := protojson.Marshal(req.GetValue())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to marshal value: %v", err)
	}

	var version int64 = 1
	shouldWrite := false

	if isNotFound {
		shouldWrite = true
	} else {
		var oldVal structpb.Value
		if err := protojson.Unmarshal(latest.Value, &oldVal); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to unmarshal old value: %v", err)
		}

		if !proto.Equal(req.GetValue(), &oldVal) || req.GetForceActuation() {
			version = latest.Version + 1
			shouldWrite = true
		}
	}

	// Get actuation UUID
	actUUID := req.GetActuationUuid()
	if actUUID == "" {
		if activeUUID, ok := s.actuationManager.GetActiveActuationUUID(nsName); ok {
			actUUID = activeUUID
		}
	}

	if shouldWrite {
		v := &Variable{
			Namespace:     nsName,
			Name:          varName,
			Version:       version,
			Value:         newValueBytes,
			CreatedAt:     s.clock.Now(),
			ActuationUUID: actUUID,
		}
		if err := s.store.PutVariable(ctx, v); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to store variable: %v", err)
		}

		s.actuationManager.RecordActuationChange(ctx, v.Namespace, v.Name, true, actUUID)

		// Enforce retention policy
		ns, err := s.store.GetNamespace(ctx, nsName)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get namespace for retention check: %v", err)
		}

		if ns.RetentionPolicyMaxAgeDays > 0 {
			cutoff := s.clock.Now().AddDate(0, 0, -int(ns.RetentionPolicyMaxAgeDays))
			if err := s.store.PruneVariables(ctx, v.Namespace, v.Name, ns.RetentionPolicyMinVersions, cutoff); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to enforce retention policy: %v", err)
			}
		}
	} else {
		s.actuationManager.RecordActuationChange(ctx, nsName, "", false, actUUID)
	}

	return &pb.PutVariableResponse{}, nil
}

// DeleteVariable deletes a variable.
func (s *Server) DeleteVariable(ctx context.Context, req *pb.DeleteVariableRequest) (*pb.DeleteVariableResponse, error) {
	ns := req.GetNamespace()
	name := req.GetName()

	if ns == "" {
		return nil, status.Error(codes.InvalidArgument, "namespace cannot be empty")
	}
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "name cannot be empty")
	}

	if !req.GetForce() {
		hasCons, err := s.store.HasConsumers(ctx, ns, name)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to check active consumers: %v", err)
		}
		if hasCons {
			return nil, status.Error(codes.FailedPrecondition, "cannot delete variable with active consumers")
		}
	}

	if err := s.store.DeleteVariable(ctx, ns, name); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to delete variable: %v", err)
	}

	if uuid := req.GetActuationUuid(); uuid != "" {
		if err := s.store.CreateActuation(ctx, &Actuation{UUID: uuid, Namespace: ns, Source: "organic", Status: "completed", CreatedAt: s.clock.Now()}, nil); err != nil {
			log.Printf("[WARNING] failed to record actuation for delete: %v", err)
		}
	}

	return &pb.DeleteVariableResponse{}, nil
}

// RegisterConsumer registers a consumer for a variable.
func (s *Server) RegisterConsumer(ctx context.Context, req *pb.RegisterConsumerRequest) (*pb.RegisterConsumerResponse, error) {
	cNS := req.GetConsumerNamespace()
	sNS := req.GetSourceNamespace()
	varName := req.GetVariableName()

	if cNS == "" || sNS == "" || varName == "" {
		return nil, status.Error(codes.InvalidArgument, "consumer_namespace, source_namespace, and variable_name cannot be empty")
	}

	// Verify consumer namespace exists
	_, err := s.store.GetNamespace(ctx, cNS)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, status.Errorf(codes.InvalidArgument, "consumer namespace %q does not exist", cNS)
		}
		return nil, status.Errorf(codes.Internal, "failed to check consumer namespace: %v", err)
	}

	// Check access policy
	if err := s.checkAccess(ctx, cNS, sNS); err != nil {
		return nil, err
	}

	// Verify variable exists first
	v, err := s.store.GetLatestVariable(ctx, sNS, varName)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, status.Errorf(codes.FailedPrecondition, "variable %s/%s does not exist", sNS, varName)
		}
		return nil, status.Errorf(codes.Internal, "failed to check variable existence: %v", err)
	}

	// Check for cycles
	cycle, err := s.hasCycle(ctx, cNS, sNS)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to detect cycles: %v", err)
	}
	if cycle {
		return nil, status.Error(codes.FailedPrecondition, "registering this dependency would introduce a cycle")
	}

	// Register consumer
	if err := s.store.RegisterConsumer(ctx, cNS, sNS, varName); err != nil {
		isCons, err2 := s.store.IsConsumer(ctx, cNS, sNS, varName)
		if err2 == nil && isCons {
			// Already registered, just proceed to return value (idempotent)
		} else {
			return nil, status.Errorf(codes.Internal, "failed to register consumer: %v", err)
		}
	}

	// Return value and nonce (version)
	var pbVal structpb.Value
	if err := protojson.Unmarshal(v.Value, &pbVal); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmarshal variable value: %v", err)
	}

	return &pb.RegisterConsumerResponse{
		Value:          &pbVal,
		ActuationNonce: v.Version,
	}, nil
}

// DeregisterConsumer deregisters a consumer for a variable.
func (s *Server) DeregisterConsumer(ctx context.Context, req *pb.DeregisterConsumerRequest) (*pb.DeregisterConsumerResponse, error) {
	cNS := req.GetConsumerNamespace()
	sNS := req.GetSourceNamespace()
	varName := req.GetVariableName()

	if cNS == "" || sNS == "" || varName == "" {
		return nil, status.Error(codes.InvalidArgument, "consumer_namespace, source_namespace, and variable_name cannot be empty")
	}

	if err := s.store.DeregisterConsumer(ctx, cNS, sNS, varName); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to deregister consumer: %v", err)
	}

	return &pb.DeregisterConsumerResponse{}, nil
}

// GetVariableValue retrieves the value of a variable for a consumer.
func (s *Server) GetVariableValue(ctx context.Context, req *pb.GetVariableValueRequest) (*pb.GetVariableValueResponse, error) {
	cNS := req.GetConsumerNamespace()
	sNS := req.GetSourceNamespace()
	varName := req.GetVariableName()

	if cNS == "" || sNS == "" || varName == "" {
		return nil, status.Error(codes.InvalidArgument, "consumer_namespace, source_namespace, and variable_name cannot be empty")
	}

	// Verify registration
	isCons, err := s.store.IsConsumer(ctx, cNS, sNS, varName)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to check registration: %v", err)
	}
	if !isCons {
		return nil, status.Errorf(codes.FailedPrecondition, "consumer %s is not registered for variable %s/%s", cNS, sNS, varName)
	}

	// Check access policy
	if err := s.checkAccess(ctx, cNS, sNS); err != nil {
		return nil, err
	}

	// Get latest value
	v, err := s.store.GetLatestVariable(ctx, sNS, varName)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "variable %s/%s not found", sNS, varName)
		}
		return nil, status.Errorf(codes.Internal, "failed to get variable: %v", err)
	}

	var pbVal structpb.Value
	if err := protojson.Unmarshal(v.Value, &pbVal); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmarshal variable value: %v", err)
	}

	return &pb.GetVariableValueResponse{
		Value:          &pbVal,
		ActuationNonce: v.Version,
	}, nil
}

func (s *Server) hasCycle(ctx context.Context, startNS, targetNS string) (bool, error) {
	visited := make(map[string]bool)
	var dfs func(ns string) (bool, error)
	dfs = func(ns string) (bool, error) {
		if ns == startNS {
			return true, nil
		}
		if visited[ns] {
			return false, nil
		}
		visited[ns] = true
		deps, err := s.store.GetDependencies(ctx, ns)
		if err != nil {
			return false, err
		}
		for _, dep := range deps {
			found, err := dfs(dep)
			if err != nil {
				return false, err
			}
			if found {
				return true, nil
			}
		}
		return false, nil
	}
	return dfs(targetNS)
}

func (s *Server) SetNamespacePolicy(ctx context.Context, req *pb.SetNamespacePolicyRequest) (*pb.SetNamespacePolicyResponse, error) {
	ns := req.GetNamespace()
	allowed := req.GetAllowedConsumers()

	if ns == "" {
		return nil, status.Error(codes.InvalidArgument, "namespace cannot be empty")
	}

	// Verify namespace exists
	_, err := s.store.GetNamespace(ctx, ns)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, status.Errorf(codes.NotFound, "namespace %q not found", ns)
		}
		return nil, status.Errorf(codes.Internal, "failed to check namespace: %v", err)
	}

	if err := s.store.SetNamespacePolicy(ctx, ns, allowed); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to set namespace policy: %v", err)
	}

	return &pb.SetNamespacePolicyResponse{}, nil
}

func (s *Server) checkAccess(ctx context.Context, consumerNS, sourceNS string) error {
	if consumerNS == sourceNS {
		return nil
	}

	ns, err := s.store.GetNamespace(ctx, sourceNS)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return status.Errorf(codes.NotFound, "source namespace %q not found", sourceNS)
		}
		return status.Errorf(codes.Internal, "failed to get source namespace: %v", err)
	}

	for _, pattern := range ns.AllowedConsumers {
		if pattern == "*" {
			return nil
		}
		matched, err := path.Match(pattern, consumerNS)
		if err != nil {
			continue
		}
		if matched {
			return nil
		}
	}

	return status.Errorf(codes.PermissionDenied, "namespace %q is not allowed to consume from %q", consumerNS, sourceNS)
}

// GetDependencyGraph returns the dependency graph, optionally filtered by a root namespace.
func (s *Server) GetDependencyGraph(ctx context.Context, req *pb.GetDependencyGraphRequest) (*pb.GetDependencyGraphResponse, error) {
	rootNS := req.GetNamespace()

	allNS, err := s.store.GetNamespaces(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get namespaces: %v", err)
	}

	allDeps, err := s.store.GetAllDependencies(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get dependencies: %v", err)
	}

	if rootNS == "" {
		respEdges := make([]*pb.DependencyEdge, len(allDeps))
		for i, d := range allDeps {
			respEdges[i] = &pb.DependencyEdge{
				ConsumerNamespace: d.Consumer,
				SourceNamespace:   d.Source,
				VariableName:     d.Variable,
			}
		}
		statuses, err := s.actuationManager.GetStatuses(ctx, allNS)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "failed to get statuses: %v", err)
		}
		return &pb.GetDependencyGraphResponse{
			Namespaces: allNS,
			Edges:      respEdges,
			Statuses:   statuses,
		}, nil
	}

	if !slices.Contains(allNS, rootNS) {
		return nil, status.Errorf(codes.NotFound, "root namespace %q not found", rootNS)
	}

	// Build adjacency maps
	downstream := make(map[string][]string)
	upstream := make(map[string][]string)
	for _, d := range allDeps {
		downstream[d.Source] = append(downstream[d.Source], d.Consumer)
		upstream[d.Consumer] = append(upstream[d.Consumer], d.Source)
	}

	targetNodes := make(map[string]bool)
	targetNodes[rootNS] = true

	// 1. Find downstream descendants (unlimited depth)
	queue := []string{rootNS}
	visitedDownstream := make(map[string]bool)
	visitedDownstream[rootNS] = true

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		for _, consumer := range downstream[curr] {
			if !visitedDownstream[consumer] {
				visitedDownstream[consumer] = true
				targetNodes[consumer] = true
				queue = append(queue, consumer)
			}
		}
	}

	// 2. Find upstream ancestors (limited to req.GetUpstreamDepth() unless < 0)
	upstreamDepth := req.GetUpstreamDepth()
	if upstreamDepth != 0 {
		type queueItem struct {
			node  string
			depth int32
		}
		uQueue := []queueItem{{node: rootNS, depth: 0}}
		visitedUpstream := make(map[string]bool)
		visitedUpstream[rootNS] = true

		for len(uQueue) > 0 {
			curr := uQueue[0]
			uQueue = uQueue[1:]

			if upstreamDepth > 0 && curr.depth >= upstreamDepth {
				continue
			}

			for _, source := range upstream[curr.node] {
				if !visitedUpstream[source] {
					visitedUpstream[source] = true
					targetNodes[source] = true
					uQueue = append(uQueue, queueItem{node: source, depth: curr.depth + 1})
				}
			}
		}
	}

	// Filter namespaces and edges
	var respNS []string
	for _, ns := range allNS {
		if targetNodes[ns] {
			respNS = append(respNS, ns)
		}
	}

	var respEdges []*pb.DependencyEdge
	for _, d := range allDeps {
		if targetNodes[d.Consumer] && targetNodes[d.Source] {
			respEdges = append(respEdges, &pb.DependencyEdge{
				ConsumerNamespace: d.Consumer,
				SourceNamespace:   d.Source,
				VariableName:     d.Variable,
			})
		}
	}

	statuses, err := s.actuationManager.GetStatuses(ctx, respNS)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get statuses: %v", err)
	}

	return &pb.GetDependencyGraphResponse{
		Namespaces: respNS,
		Edges:      respEdges,
		Statuses:   statuses,
	}, nil
}



// AuditInterceptor returns a gRPC unary server interceptor that logs state-changing operations to the store.
func AuditInterceptor(store Store, clock clockwork.Clock) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		resp, err := handler(ctx, req)
		if err != nil {
			return resp, err
		}

		action := ""
		target := ""

		switch info.FullMethod {
		case "/varlet.v1.VarletService/RegisterNamespace":
			action = "RegisterNamespace"
			if r, ok := req.(*pb.RegisterNamespaceRequest); ok {
				target = r.GetName()
			}
		case "/varlet.v1.VarletService/SetNamespacePolicy":
			action = "SetNamespacePolicy"
			if r, ok := req.(*pb.SetNamespacePolicyRequest); ok {
				target = r.GetNamespace()
			}
		case "/varlet.v1.VarletService/PutVariable":
			action = "PutVariable"
			if r, ok := req.(*pb.PutVariableRequest); ok {
				target = r.GetNamespace() + "/" + r.GetName()
			}
		case "/varlet.v1.VarletService/DeleteVariable":
			action = "DeleteVariable"
			if r, ok := req.(*pb.DeleteVariableRequest); ok {
				target = r.GetNamespace() + "/" + r.GetName()
			}
		case "/varlet.v1.VarletService/RegisterConsumer":
			action = "RegisterConsumer"
			if r, ok := req.(*pb.RegisterConsumerRequest); ok {
				target = r.GetConsumerNamespace() + " -> " + r.GetSourceNamespace() + "/" + r.GetVariableName()
			}
		case "/varlet.v1.VarletService/DeregisterConsumer":
			action = "DeregisterConsumer"
			if r, ok := req.(*pb.DeregisterConsumerRequest); ok {
				target = r.GetConsumerNamespace() + " -> " + r.GetSourceNamespace() + "/" + r.GetVariableName()
			}
		}

		if action != "" {
			actor := "anonymous"
			if md, ok := metadata.FromIncomingContext(ctx); ok {
				if actors := md.Get("x-actor"); len(actors) > 0 {
					actor = actors[0]
				}
			}

			var details string
			if protoReq, ok := req.(proto.Message); ok {
				if b, err := protojson.Marshal(protoReq); err == nil {
					details = string(b)
				}
			}

			auditLog := &AuditLog{
				Timestamp: clock.Now(),
				Actor:     actor,
				Action:    action,
				Target:    target,
				Details:   details,
			}
			if err := store.WriteAuditLog(ctx, auditLog); err != nil {
				log.Printf("[ERROR] failed to write audit log: %v", err)
			}
		}

		return resp, err
	}
}

// Stop is a no-op.
func (s *Server) Stop() {}






