// Package workspacefilescontroller hosts the dsh
// @deepseek-ai/dsh-api-workspace-files port: the workspace-files
// Remote namespace that the Sidebar `files` tab, the Sidebar `text`
// document preview, and ui-deliverables' native-open gate all
// consume.
//
// Wire namespace: workspaceFiles.{stat,read,readBytes,readAll,
// readRelated,list,changes}. Stream endpoint: workspaceFiles/changes.
// The "workspaceFileScope" lookup is NOT auto-resolved by go-harness'
// typert (no dsh typert lookup registry here); the controller
// resolves the SessionId on the server by looking up the live
// session store first, then the persisted header, then falling back
// to the deployment-level sandboxPolicy.workspaceRoot. The wire
// field name is `workspaceFileScopeId` (a SessionId string) to
// match dsh exactly — see dsh api/workspace-files/src/index.ts
// `TypertLookup` registration and types.ts:60-66.
package workspacefilescontroller

// ServiceName is the cordis service key (dsh context proxy).
const ServiceName = "workspaceFilesController"

// LoaderName is the cordis.yml entry / loader.Register key.
const LoaderName = "workspace-files-controller"
