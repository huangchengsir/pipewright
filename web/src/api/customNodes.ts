/**
 * Custom nodes API — reuse library Tier 2 (à la Jenkins custom steps / 云效自建任务模板).
 *
 * Named, reusable single-node definitions: an underlying job type + a config snapshot.
 * The user configures a node on the canvas (often a `templated`/`script` custom node),
 * saves it ("存为自定义节点"), then picks it from the node picker to insert a Job with the
 * saved config pre-filled. Complements pipeline templates (which reuse a whole stage span).
 *
 *   GET    /api/custom-nodes       → { customNodes: CustomNode[] }
 *   POST   /api/custom-nodes       → CustomNode   (needs CSRF)
 *   GET    /api/custom-nodes/{id}  → CustomNode
 *   PUT    /api/custom-nodes/{id}  → CustomNode   (needs CSRF)
 *   DELETE /api/custom-nodes/{id}  → 204          (needs CSRF)
 *
 * config is a free-form KV snapshot of Job.config (no schema enforced); carries no
 * plaintext secret (same shape as a pipeline spec — secrets stay vault references).
 */

import { http, type HttpOptions } from './http'

export interface CustomNode {
  id: string
  name: string
  description: string
  /** Underlying job type (e.g. 'templated', 'script', 'build_frontend'). */
  nodeType: string
  summary: string
  config: Record<string, unknown>
  createdAt: string
  updatedAt: string
  latestVersion?: number
  draftRevision?: string
}

export interface SaveCustomNodeInput {
  name: string
  description?: string
  nodeType: string
  summary?: string
  config: Record<string, unknown>
}

interface ListCustomNodesResponse {
  customNodes: CustomNode[]
}

export async function listCustomNodes(options?: HttpOptions): Promise<CustomNode[]> {
  const res = await http.get<ListCustomNodesResponse>('/api/custom-nodes', options)
  return res.customNodes ?? []
}

export async function getCustomNode(id: string, options?: HttpOptions): Promise<CustomNode> {
  return http.get<CustomNode>(`/api/custom-nodes/${id}`, options)
}

export async function createCustomNode(input: SaveCustomNodeInput, options?: HttpOptions): Promise<CustomNode> {
  return http.post<CustomNode>('/api/custom-nodes', input, options)
}

export async function updateCustomNode(
  id: string,
  input: SaveCustomNodeInput,
  options?: HttpOptions,
): Promise<CustomNode> {
  return http.put<CustomNode>(`/api/custom-nodes/${id}`, input, options)
}

export async function deleteCustomNode(id: string, options?: HttpOptions): Promise<void> {
  await http.delete<void>(`/api/custom-nodes/${id}`, options)
}

export interface CustomNodeVersion {
  version: number
  nodeType: string
  summary: string
  config?: Record<string, unknown>
  createdAt: string
}

export interface CustomNodeRolloutJob {
  jobId: string
  jobName: string
  currentVersion: number
  changed: string[]
  kept: string[]
  conflicts: string[]
}

export interface CustomNodeRolloutProject {
  projectId: string
  projectName: string
  revision: number
  canApply: boolean
  jobs: CustomNodeRolloutJob[]
}

type TrialEnvironment = { id: string; name: string }
type NodeProjectSelection = { projectId: string; revision: number }
type RolloutResult = { projectId: string; outcome: 'applied' | 'review_required' }

function versionPath(nodeId: string, version?: number): string {
  return `/api/custom-nodes/${encodeURIComponent(nodeId)}/versions${version === undefined ? '' : `/${version}`}`
}
export function listCustomNodeVersions(nodeId: string, options?: HttpOptions) {
  return http.get<{ versions: CustomNodeVersion[] }>(versionPath(nodeId), options)
}
export function getCustomNodeVersion(nodeId: string, version: number, options?: HttpOptions) {
  return http.get<CustomNodeVersion>(versionPath(nodeId, version), options)
}
export function publishCustomNodeVersion(nodeId: string, expectedVersion: number, draftRevision: string, options?: HttpOptions) {
  return http.post<CustomNodeVersion>(versionPath(nodeId), { expectedVersion, draftRevision }, options)
}
export function previewCustomNodeRollout(nodeId: string, version: number, after: string, options?: HttpOptions) {
  const query = new URLSearchParams({ after })
  return http.get<{projects: CustomNodeRolloutProject[]; next: string}>(`${versionPath(nodeId, version)}/rollout?${query}`, options)
}
export function getCustomNodeTrialEnvironments(nodeId: string, version: number, projectId: string, options?: HttpOptions) {
  const query = new URLSearchParams({ projectId })
  return http.get<{environments: TrialEnvironment[]}>(`${versionPath(nodeId, version)}/trial-environments?${query}`, options)
}
export function startCustomNodeTrial(
  nodeId: string,
  version: number,
  input: NodeProjectSelection & { environmentId: string; branch: string; requestId: string },
  options?: HttpOptions,
) {
  return http.post<{runId: string; status: string}>(`${versionPath(nodeId, version)}/trial`, input, options)
}
export function verifyCustomNodeTrial(nodeId: string, version: number, runId: string, options?: HttpOptions) {
  const query = new URLSearchParams({ runId })
  return http.get<{ verified: boolean }>(`${versionPath(nodeId, version)}/trial-proof?${query}`, options)
}
export function applyCustomNodeRollout(nodeId: string, version: number, trialRunId: string, projects: NodeProjectSelection[], options?: HttpOptions) {
  return http.post<{results: RolloutResult[]}>(`${versionPath(nodeId, version)}/rollout`, { trialRunId, projects }, options)
}
