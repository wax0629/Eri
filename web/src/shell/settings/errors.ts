import { ApiError, StaleSnapshotError } from '../../api/client';

const FIELD_LABELS: Record<string, string> = {
  provider_id: 'Provider ID',
  provider: 'Provider ID',
  model_id: '模型 ID',
  id: '模型 ID',
  wire_api: 'Wire 协议',
  base_url: 'Base URL',
  favorites: '收藏列表',
  key: 'API Key',
  token: 'Bearer Token',
  header: '自定义 Header',
  prefix: 'Header 前缀',
  merge: '合并参数',
};

function describeField(details?: Record<string, unknown>): string {
  const field = typeof details?.field === 'string' ? details.field : '';
  if (!field) return '';
  return FIELD_LABELS[field] ? `${FIELD_LABELS[field]}（${field}）` : field;
}

/**
 * Formats ApiError and transport failures into clear, restrained Chinese messages.
 * Never echoes submitted secrets.
 */
export function formatSettingsError(err: unknown, actionLabel?: string): string {
  const prefix = actionLabel ? `${actionLabel}失败：` : '';

  if (err instanceof ApiError) {
    const field = describeField(err.details);
    const serverDetail = err.message && err.message !== `HTTP ${err.status}` ? err.message : '';

    switch (err.code) {
      case 'invalid_input':
        return `${prefix}参数校验未通过（400）${field ? `，请检查 ${field}` : ''}${serverDetail ? `：${serverDetail}` : '。'}`;
      case 'not_found':
        return `${prefix}未找到对应资源或上游模型端点（404）${serverDetail ? `：${serverDetail}` : '。'}`;
      case 'conflict':
        return `${prefix}配置已被并发修改（409 conflict），请刷新后重试。`;
      case 'auth_not_configured':
        return `${prefix}凭据未配置或引用的环境变量为空（422 auth_not_configured），请先设置 API Key 或对应环境变量。`;
      case 'rate_limited':
        return `${prefix}上游接口触发限流（429 rate_limited），请稍后再试。`;
      case 'upstream_error':
        return `${prefix}上游接口返回异常（502 upstream_error，可能为上游鉴权拒绝、网络不可达或响应格式异常）${serverDetail ? `：${serverDetail}` : '。'}`;
      case 'request_too_large':
        return `${prefix}请求体积超过服务端 1 MiB 限制（413）。`;
      case 'runtime_closed':
        return `${prefix}本地 Go Runtime 当前不可用或已关闭（503）。`;
      case 'internal_error':
        return `${prefix}服务端内部错误（500），请检查本地后端日志。`;
      default:
        return `${prefix}请求失败（HTTP ${err.status} · ${err.code}）${serverDetail ? `：${serverDetail}` : '。'}`;
    }
  }

  if (err instanceof StaleSnapshotError) {
    return `${prefix}检测到本地服务已重启，请点击刷新重新同步最新配置。`;
  }

  if (err instanceof TypeError) {
    return `${prefix}无法连接本地 Go Runtime API，请确认 eri serve 正在运行。`;
  }

  if (err instanceof Error && err.message) {
    return `${prefix}${err.message}`;
  }

  return `${prefix}发生未知错误，请稍后重试。`;
}
