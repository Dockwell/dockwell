// SPDX-License-Identifier: Apache-2.0

// The Dockwell API for TypeScript: messages and service descriptors generated
// from proto/. Pair a service with a Connect transport to call it:
//
//   import { createClient } from "@connectrpc/connect";
//   import { SystemService } from "@dockwell/api";
//   const system = createClient(SystemService, transport);
//   const { build } = await system.getVersion({});
//
// ChangeService.planDockerUpgrade returns a reviewed fleet plan. Use
// manageDockerUpgrade on that change to recheck availability or release a hold.
// ChangeService.planSshKeyRotation reviews public keys for one account.
// Use manageSshKeyRotation to skip a waiting server or stop the rollout.

export * from "./gen/dockwell/catalog/v1alpha1/entry_pb";
export * from "./gen/dockwell/resource/v1alpha1/specs_pb";
export * from "./gen/dockwell/v1/alert_pb";
export * from "./gen/dockwell/v1/audit_pb";
export * from "./gen/dockwell/v1/auth_pb";
export * from "./gen/dockwell/v1/backup_pb";
export * from "./gen/dockwell/v1/build_pb";
export * from "./gen/dockwell/v1/catalog_pb";
export * from "./gen/dockwell/v1/change_pb";
export * from "./gen/dockwell/v1/compose_pb";
export * from "./gen/dockwell/v1/connection_pb";
export * from "./gen/dockwell/v1/container_pb";
export * from "./gen/dockwell/v1/control_backup_pb";
export * from "./gen/dockwell/v1/control_move_pb";
export * from "./gen/dockwell/v1/database_pb";
export * from "./gen/dockwell/v1/docker_pb";
export * from "./gen/dockwell/v1/domain_pb";
export * from "./gen/dockwell/v1/drain_pb";
export * from "./gen/dockwell/v1/event_pb";
export * from "./gen/dockwell/v1/file_pb";
export * from "./gen/dockwell/v1/firewall_pb";
export * from "./gen/dockwell/v1/githook_pb";
export * from "./gen/dockwell/v1/gitkey_pb";
export * from "./gen/dockwell/v1/gitprovider_pb";
export * from "./gen/dockwell/v1/health_pb";
export * from "./gen/dockwell/v1/image_pb";
export * from "./gen/dockwell/v1/import_pb";
export * from "./gen/dockwell/v1/log_pb";
export * from "./gen/dockwell/v1/member_pb";
export * from "./gen/dockwell/v1/options_pb";
export * from "./gen/dockwell/v1/preview_pb";
export * from "./gen/dockwell/v1/process_pb";
export * from "./gen/dockwell/v1/resource_pb";
export * from "./gen/dockwell/v1/server_pb";
export * from "./gen/dockwell/v1/service_pb";
export * from "./gen/dockwell/v1/service_update_pb";
export * from "./gen/dockwell/v1/settings_pb";
export * from "./gen/dockwell/v1/system_pb";
export * from "./gen/dockwell/v1/task_pb";
export * from "./gen/dockwell/v1/terminal_pb";
export * from "./gen/dockwell/v1/token_pb";
export * from "./gen/dockwell/v1/update_pb";
export * from "./gen/dockwell/v1/variable_pb";
export * from "./gen/dockwell/v1/volume_pb";
export * from "./gen/dockwell/v1/website_pb";
// The REST paths and field behaviours the schema declares, which name the CLI's
// commands and flags, as a panel that writes a CLI command reads them.
export { http } from "./gen/google/api/annotations_pb";
export { FieldBehavior, field_behavior } from "./gen/google/api/field_behavior_pb";
export * from "./gen/streams";
export * from "./streams";
