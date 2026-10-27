//
//  Generated code. Do not modify.
//  source: v1/workflow.proto
//

import "package:connectrpc/connect.dart" as connect;
import "workflow.pb.dart" as v1workflow;

abstract final class WorkflowService {
  /// Fully-qualified name of the WorkflowService service.
  static const name = 'workflow.v1.WorkflowService';

  static const createWorkflow = connect.Spec(
    '/$name/CreateWorkflow',
    connect.StreamType.unary,
    v1workflow.CreateWorkflowRequest.new,
    v1workflow.CreateWorkflowResponse.new,
  );

  static const getWorkflow = connect.Spec(
    '/$name/GetWorkflow',
    connect.StreamType.unary,
    v1workflow.GetWorkflowRequest.new,
    v1workflow.GetWorkflowResponse.new,
  );

  static const listWorkflows = connect.Spec(
    '/$name/ListWorkflows',
    connect.StreamType.unary,
    v1workflow.ListWorkflowsRequest.new,
    v1workflow.ListWorkflowsResponse.new,
  );

  static const activateWorkflow = connect.Spec(
    '/$name/ActivateWorkflow',
    connect.StreamType.unary,
    v1workflow.ActivateWorkflowRequest.new,
    v1workflow.ActivateWorkflowResponse.new,
  );

  static const archiveWorkflow = connect.Spec(
    '/$name/ArchiveWorkflow',
    connect.StreamType.unary,
    v1workflow.ArchiveWorkflowRequest.new,
    v1workflow.ArchiveWorkflowResponse.new,
  );

  /// RegisterConnectRoute records the base URL that serves a proto package
  /// prefix for connect.call steps. Trustage calls a route with its own
  /// service token, so only internal service accounts may register, the host
  /// must be on the TRUSTAGE_CONNECT_ROUTE_HOSTS allowlist, and the first
  /// registrant owns the prefix. The owner may re-register (idempotent).
  static const registerConnectRoute = connect.Spec(
    '/$name/RegisterConnectRoute',
    connect.StreamType.unary,
    v1workflow.RegisterConnectRouteRequest.new,
    v1workflow.RegisterConnectRouteResponse.new,
  );

  /// ListConnectRoutes lists the connect.call routes in force: the operator's
  /// TRUSTAGE_CONNECT_ROUTES entries and the registered ones.
  static const listConnectRoutes = connect.Spec(
    '/$name/ListConnectRoutes',
    connect.StreamType.unary,
    v1workflow.ListConnectRoutesRequest.new,
    v1workflow.ListConnectRoutesResponse.new,
  );
}
