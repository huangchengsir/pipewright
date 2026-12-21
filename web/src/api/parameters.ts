import {configWriteOptions} from './configRevision'
/**
 * Parameters API — 项目级「类型化运行参数定义」(P0 typed params).
 *
 * GET /api/projects/{id}/parameters → { parameters: ParamDef[] }
 * PUT /api/projects/{id}/parameters → 同上 (needs CSRF)
 *
 * 手动触发弹窗据此渲染类型化控件(枚举→下拉、布尔→开关、数字→数字框)并校验;
 * 无定义则回退自由 KV(向后兼容)。执行期仍以 key=value 注入容器(同 Story 8-11)。
 * secret 绝不作明文参数 —— 仍走 vault 引用。
 */

import { http, type HttpOptions } from './http'
import { bindConfigRevision, configRevisionOf } from './configRevision'
import { t } from '../i18n'

export type ParamType = 'string' | 'choice' | 'boolean' | 'number'

export interface ParamDef {
  key: string
  label: string
  type: ParamType
  default: string
  options?: string[]
  required: boolean
  allowPreset?: boolean
}

export interface RunParameterPreset {
  id: string
  name: string
  values: Record<string, string> | null
  needsReview: boolean
}

export interface RunParameterPresets {
  items: RunParameterPreset[]
  allowedKeys: string[]
}

function presetPath(projectId: string): string {
  return `/api/projects/${encodeURIComponent(projectId)}/parameter-presets`
}

export async function getParameterPresets(projectId: string, options: HttpOptions): Promise<RunParameterPresets> {
  return http.get<RunParameterPresets>(presetPath(projectId), options)
}

export async function saveParameterPreset(projectId: string, input: { id: string; name: string; values: Record<string, string> }, revision: string, options: HttpOptions) {
  return http.put<{ id: string }>(presetPath(projectId), input, configWriteOptions(revision, options))
}

export function deleteParameterPreset(projectId: string, id: string, revision: string, options: HttpOptions) {
  return http.delete<{ id: string }>(`${presetPath(projectId)}/${encodeURIComponent(id)}`, configWriteOptions(revision, options))
}

interface ParametersResponse {
  parameters: ParamDef[]
}

export async function getParameters(projectId: string, options:HttpOptions={}): Promise<ParamDef[]> {
  const res = await http.get<ParametersResponse>(`/api/projects/${projectId}/parameters`,{...options,throwOnUnauthorized:true})
  return bindConfigRevision(res.parameters ?? [], configRevisionOf(res))
}

export async function saveParameters(projectId: string, parameters: ParamDef[], expectedRevision?: string, options:HttpOptions={}): Promise<ParamDef[]> {
  const res = await http.put<ParametersResponse>(`/api/projects/${projectId}/parameters`, { parameters }, configWriteOptions(expectedRevision,{...options,throwOnUnauthorized:true}))
  return bindConfigRevision(res.parameters ?? [], configRevisionOf(res))
}

/**
 * 参数类型下拉选项。label 经 t() 解析 → 用函数形式,使翻译在调用时求值(随语言切换更新)。
 */
export function paramTypeOptions(): ReadonlyArray<{ value: ParamType; label: string }> {
  return [
    { value: 'string', label: t('labels.paramTypeString') },
    { value: 'choice', label: t('labels.paramTypeChoice') },
    { value: 'boolean', label: t('labels.paramTypeBoolean') },
    { value: 'number', label: t('labels.paramTypeNumber') },
  ]
}

/**
 * 客户端校验「触发时填的值」是否满足定义(与后端 ResolveParams 同规则),返回首个错误信息或 ''。
 * 用于触发弹窗提交前的即时反馈;后端仍会再校验一次(422)。
 */
export function validateParamValues(defs: readonly ParamDef[], values: Record<string, string>): string {
  for (const d of defs) {
    const raw = values[d.key]
    const v = (raw ?? '').trim() !== '' ? raw : d.default
    if ((v ?? '').trim() === '') {
      if (d.required) return t('labels.paramRequired', { label: d.label })
      continue
    }
    if (d.type === 'number' && Number.isNaN(Number(v))) return t('labels.paramNotNumber', { label: d.label })
    if (d.type === 'boolean' && v !== 'true' && v !== 'false') return t('labels.paramNotBoolean', { label: d.label })
    if (d.type === 'choice' && !(d.options ?? []).includes(v)) return t('labels.paramNotInChoice', { label: d.label })
  }
  return ''
}
