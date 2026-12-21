import { http, type HttpOptions } from './http'

export type UsageKind = 'credential' | 'server' | 'variable_group' | 'custom_node'
export interface UsageReference {
  projectId?: string
  projectName?: string
  location: 'repository' | 'node' | 'stage' | 'build' | 'step' | 'environment' | 'trigger' | 'runner' | 'server'
  label?: string
  environment?: string
  serverId?: string
  version?: number
}

export function listResourceUsage(kind: UsageKind, id: string, page: number, search: string, options?: HttpOptions) {
  const query = new URLSearchParams({ page: String(page), q: search })
  const resource = encodeURIComponent(id)
  return http.get<{ items: UsageReference[]; total: number; incomplete: boolean }>(
    `/api/resource-usage/${kind}/${resource}?${query}`, options,
  )
}
