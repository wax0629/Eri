import {
  buildQueryString,
  formatApiError,
  getApiErrorCode,
  isApiErrorCode,
  request,
  type ApiErrorMessageMap,
} from './transport';
import type {
  CreateHostDirInput,
  CreateHostDirResponse,
  HostDirEntry,
  HostDirShortcut,
  HostDirShortcutKind,
  HostDirsQuery,
  HostDirsResponse,
} from './types';

export type {
  CreateHostDirInput,
  CreateHostDirResponse,
  HostDirEntry,
  HostDirShortcut,
  HostDirShortcutKind,
  HostDirsQuery,
  HostDirsResponse,
};

const HOST_DIR_ERROR_MESSAGES: ApiErrorMessageMap = {
  invalid_input: '路径或文件夹名称格式无效，请检查后重试',
  forbidden: '无权访问或写入该本机目录',
  not_found: '目标目录在本机不存在',
  conflict: '同名文件夹或文件已存在，请更换名称',
  runtime_closed: 'Eri 后端已关闭，请稍后重试',
};

export function getHostDirErrorCode(error: unknown): string | null {
  return getApiErrorCode(error);
}

export function isHostDirErrorCode(error: unknown, code: string): boolean {
  return isApiErrorCode(error, code);
}

export function formatHostDirError(error: unknown, fallback: string): string {
  return formatApiError(error, fallback, HOST_DIR_ERROR_MESSAGES);
}

export function listHostDirs(
  params?: HostDirsQuery,
  signal?: AbortSignal,
): Promise<HostDirsResponse> {
  return request<HostDirsResponse>(
    'GET',
    `/api/fs/dirs${buildQueryString(
      {
        path: params?.path,
        show_hidden: params?.show_hidden,
        prefix: params?.prefix,
        limit: params?.limit,
      },
      { omitEmpty: true },
    )}`,
    undefined,
    signal,
  );
}

export function createHostDir(
  input: CreateHostDirInput,
  signal?: AbortSignal,
): Promise<CreateHostDirResponse> {
  return request<CreateHostDirResponse>(
    'POST',
    '/api/fs/dirs',
    {
      parent_path: input.parent_path,
      name: input.name,
    },
    signal,
  );
}

export const fsApi = {
  listHostDirs,
  createHostDir,
};

export type FsApi = typeof fsApi;
