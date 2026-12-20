/**
 * AI Workbench 整站嵌入（Sub2API 账号 + 余额模式）的账号交接 API。
 *
 * 流程（同源）：
 *   1. 读到 enabled=true → 仍按现有流程创建/复用用户专用 API Key（需要密码/TOTP/Passkey 校验）；
 *   2. 把 key_id + api_key 明文交给 `/embed/workbench/ticket`，换一张一次性 ticket（30s）；
 *   3. iframe 指向 `${appPath}`；等子页面 postMessage `workbench-embed:ready` 后，
 *      用 postMessage 把 ticket 交给它（ticket 不进 URL、不进 localStorage）；
 *   4. 子页面后端拿 ticket 到 Sub2API 换用户与 key（X-Embed-Secret，服务间）。
 *
 * 开关与路径由服务端环境变量控制（默认关闭）：config 拉不到/未启用一律按关闭处理，
 * 老部署的 `/canvas/` 行为完全不受影响。
 */

import { apiClient } from './client'

export interface WorkbenchEmbedConfig {
  enabled: boolean
  /** iframe 指向的站内路径，例如 /aib */
  appPath?: string
  /** ticket 有效期（秒） */
  ticketTtlSeconds?: number
}

export interface WorkbenchEmbedTicket {
  ticket: string
  expiresIn: number
}

const DISABLED: WorkbenchEmbedConfig = { enabled: false }

/**
 * 读嵌入开关。失败（旧后端没有这个路由 / 网络问题）按「未启用」处理：
 * 宁可走回老画布，也不能让一个可选功能的探测失败把整个页面卡住。
 */
export async function getWorkbenchEmbedConfig(): Promise<WorkbenchEmbedConfig> {
  try {
    const { data } = await apiClient.get<WorkbenchEmbedConfig>('/embed/workbench/config', {
      skipAuthHeader: true,
      silentStepUp: true,
    })
    if (!data || data.enabled !== true) return DISABLED
    return data
  } catch {
    return DISABLED
  }
}

/**
 * 用当前登录会话 + 用户 API Key 明文换一次性交接 ticket。
 * 返回值里的 ticket 只能经由同源 postMessage 交给 iframe，不能写进 URL 或存储。
 */
export async function createWorkbenchEmbedTicket(keyId: number, apiKey: string): Promise<WorkbenchEmbedTicket> {
  const { data } = await apiClient.post<WorkbenchEmbedTicket>('/embed/workbench/ticket', {
    key_id: keyId,
    api_key: apiKey,
  })
  if (!data || typeof data.ticket !== 'string' || data.ticket === '') {
    throw new Error('workbench embed ticket missing')
  }
  return { ticket: data.ticket, expiresIn: Number(data.expiresIn) || 0 }
}
