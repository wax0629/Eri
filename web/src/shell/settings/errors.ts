import { ApiError, StaleSnapshotError } from '../../api/client';

export interface SettingsErrorInfo {
  summary: string;
  detail?: string;
}

const FIELD_LABELS: Record<string, string> = {
  provider_id: '服务标识',
  provider: '服务标识',
  model_id: '模型标识',
  id: '模型标识',
  wire_api: '协议',
  base_url: 'URL',
  key: 'API Key',
  token: 'API Key',
};

function describeField(details?: Record<string, unknown>): string {
  const field = typeof details?.field === 'string' ? details.field : '';
  if (!field) return '';
  return FIELD_LABELS[field] ?? field;
}

function buildApiDetail(err: ApiError): string {
  const serverMsg = err.message && err.message !== `HTTP ${err.status}` ? err.message : '';
  const field = typeof err.details?.field === 'string' ? ` [field=${err.details.field}]` : '';
  return `HTTP ${err.status} · ${err.code}${field}${serverMsg ? `: ${serverMsg}` : ''}`;
}

/**
 * Formats ApiError and transport failures into a gentle user-facing summary
 * plus an optional technical detail string for progressive disclosure.
 * Never echoes submitted secrets.
 */
export function formatSettingsErrorInfo(err: unknown, actionLabel?: string): SettingsErrorInfo {
  const prefix = actionLabel ? `${actionLabel}失败：` : '';

  if (err instanceof ApiError) {
    const field = describeField(err.details);
    const detail = buildApiDetail(err);

    switch (err.code) {
      case 'invalid_input':
        return {
          summary: `${prefix}填写的参数格式不正确${field ? `，请检查${field}` : ''}。`,
          detail,
        };
      case 'not_found':
        return {
          summary: `${prefix}未找到对应的服务或接口地址，请检查 URL 与所选协议是否匹配。`,
          detail,
        };
      case 'conflict':
        return {
          summary: `${prefix}配置已被其他操作更新，请刷新后再试。`,
          detail,
        };
      case 'auth_not_configured':
        return {
          summary: `${prefix}尚未配置有效的 Key，或引用的环境变量当前未生效。`,
          detail,
        };
      case 'rate_limited':
        return {
          summary: `${prefix}上游服务暂时限流，请稍后再试。`,
          detail,
        };
      case 'upstream_error':
        return {
          summary: `${prefix}无法连接上游服务，请检查 URL、协议或 Key 是否正确。`,
          detail,
        };
      case 'request_too_large':
        return {
          summary: `${prefix}提交的数据超出服务端限制。`,
          detail,
        };
      case 'runtime_closed':
        return {
          summary: `${prefix}本地服务当前不可用或已停止。`,
          detail,
        };
      case 'internal_error':
        return {
          summary: `${prefix}本地服务处理时出现异常，请稍后重试。`,
          detail,
        };
      default:
        return {
          summary: `${prefix}请求未能完成，请检查配置后重试。`,
          detail,
        };
    }
  }

  if (err instanceof StaleSnapshotError) {
    return {
      summary: `${prefix}检测到本地服务已重启，请重新检查或刷新配置。`,
      detail: err.message || 'StaleSnapshotError',
    };
  }

  if (err instanceof TypeError) {
    return {
      summary: `${prefix}无法连接到本地服务，请确认工作台后端正在运行。`,
      detail: err.message || 'Network TypeError',
    };
  }

  if (err instanceof Error && err.message) {
    return {
      summary: `${prefix}操作未能完成，请稍后重试。`,
      detail: err.message,
    };
  }

  return {
    summary: `${prefix}发生未知错误，请稍后重试。`,
  };
}

export function formatSettingsError(err: unknown, actionLabel?: string): string {
  return formatSettingsErrorInfo(err, actionLabel).summary;
}
