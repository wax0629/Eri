import { isValidElement, memo, useState, type ReactNode } from 'react';
import ReactMarkdown, { type Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';
import { Check, Copy, ExternalLink, Image as ImageIcon } from 'lucide-react';

const REMARK_PLUGINS = [remarkGfm];

/* ============================================================================
 * 零闪烁轻量语法着色（完全遵循「冷瓷白 × 雾银灰 / 曜石黑 × 冷石墨」矿物语义色令牌）
 * ============================================================================ */

const KEYWORDS = new Set([
  'package',
  'import',
  'func',
  'return',
  'if',
  'else',
  'for',
  'range',
  'var',
  'const',
  'type',
  'struct',
  'interface',
  'defer',
  'go',
  'select',
  'case',
  'switch',
  'default',
  'map',
  'chan',
  'export',
  'from',
  'async',
  'await',
  'let',
  'function',
  'class',
  'new',
  'try',
  'catch',
]);

const LITERALS_AND_TYPES = new Set([
  'true',
  'false',
  'nil',
  'null',
  'undefined',
  'error',
  'string',
  'int',
  'int64',
  'float64',
  'bool',
  'byte',
  'Context',
  'StepOutcome',
  'StopReason',
  'StopReasonLength',
  'StopReasonEndTurn',
  'StopReasonToolUse',
  'ActionState',
]);

const TOKEN_REGEX =
  /(\/\/[^\n]*|#[^\n]*)|("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|`[^`]*`)|\b(\d+(?:\.\d+)?)\b|\b([A-Za-z_][A-Za-z0-9_]*)\b/g;

export function tokenizeCodeLine(line: string): ReactNode[] {
  if (!line) return [''];
  const nodes: ReactNode[] = [];
  let lastIndex = 0;
  let match: RegExpExecArray | null;
  TOKEN_REGEX.lastIndex = 0;

  while ((match = TOKEN_REGEX.exec(line)) !== null) {
    if (match.index > lastIndex) {
      nodes.push(line.slice(lastIndex, match.index));
    }
    const [full, comment, strLiteral, numLiteral, ident] = match;
    const key = `${match.index}-${full.length}`;

    if (comment !== undefined) {
      nodes.push(
        <span key={key} style={{ color: 'var(--text-muted)' }}>
          {comment}
        </span>
      );
    } else if (strLiteral !== undefined) {
      nodes.push(
        <span key={key} style={{ color: 'var(--status-success-text)' }}>
          {strLiteral}
        </span>
      );
    } else if (numLiteral !== undefined) {
      nodes.push(
        <span key={key} style={{ color: 'var(--status-warning-text)' }}>
          {numLiteral}
        </span>
      );
    } else if (ident !== undefined) {
      if (KEYWORDS.has(ident)) {
        nodes.push(
          <span key={key} style={{ color: 'var(--accent-text)', fontWeight: 500 }}>
            {ident}
          </span>
        );
      } else if (LITERALS_AND_TYPES.has(ident) || /^[A-Z][A-Za-z0-9]+$/.test(ident)) {
        nodes.push(
          <span key={key} style={{ color: 'var(--status-info-text)' }}>
            {ident}
          </span>
        );
      } else {
        nodes.push(ident);
      }
    } else {
      nodes.push(full);
    }

    lastIndex = match.index + full.length;
  }

  if (lastIndex < line.length) {
    nodes.push(line.slice(lastIndex));
  }

  return nodes;
}

interface CodeBlockProps {
  code: string;
  language: string;
}

export const EditorialCodeBlock = memo(function EditorialCodeBlock({ code, language }: CodeBlockProps) {
  const [copied, setCopied] = useState(false);
  const normalized = code.replace(/\n$/, '');
  const lines = normalized.split('\n');
  const displayLang = language || 'code';

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(normalized);
    } catch {
      // 忽略受限剪贴板环境异常
    }
    setCopied(true);
    window.setTimeout(() => setCopied(false), 1600);
  };

  return (
    <div
      className="my-3.5 overflow-hidden rounded-[10px]"
      style={{
        backgroundColor: 'var(--bg-code)',
        border: '1px solid var(--border-subtle)',
      }}
    >
      <div
        className="flex items-center justify-between px-3.5 py-1.5 select-none"
        style={{
          borderBottom: '1px solid var(--border-subtle)',
        }}
      >
        <span
          className="font-mono text-[11.5px] lowercase"
          style={{ color: 'var(--text-muted)' }}
        >
          {displayLang}
        </span>

        <button
          type="button"
          onClick={handleCopy}
          className="eri-pressable inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[12px] hover:bg-[var(--bg-hover)]"
          style={{
            color: copied ? 'var(--status-success-text)' : 'var(--text-muted)',
          }}
        >
          {copied ? <Check size={12} /> : <Copy size={12} />}
          <span>{copied ? '已复制' : '复制'}</span>
        </button>
      </div>

      <div className="overflow-x-auto py-3">
        <pre className="m-0 font-mono text-[13px] leading-[1.68]">
          <code>
            {lines.map((line, idx) => (
              <div key={idx} className="flex px-3.5">
                <span
                  className="w-6 shrink-0 select-none pr-3 text-right text-[11.5px] tabular-nums"
                  style={{ color: 'var(--text-faint)' }}
                  aria-hidden="true"
                >
                  {idx + 1}
                </span>
                <span
                  className="min-w-0 flex-1 whitespace-pre"
                  style={{ color: 'var(--text-primary)' }}
                >
                  {tokenizeCodeLine(line.replace(/\t/g, '    '))}
                </span>
              </div>
            ))}
          </code>
        </pre>
      </div>
    </div>
  );
});

function extractTextFromChildren(node: ReactNode): string {
  if (typeof node === 'string' || typeof node === 'number') {
    return String(node);
  }
  if (Array.isArray(node)) {
    return node.map(extractTextFromChildren).join('');
  }
  if (isValidElement<{ children?: ReactNode }>(node)) {
    return extractTextFromChildren(node.props.children);
  }
  return '';
}

function isSafeHttpUrl(url: string): boolean {
  const trimmed = url.trim();
  if (!trimmed) return false;
  if (trimmed.startsWith('/')) return !trimmed.startsWith('//');
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === 'http:' || parsed.protocol === 'https:';
  } catch {
    return false;
  }
}

/**
 * 防止助手回复或历史回放中夹带的外链图片自动发起出站请求。
 * 默认展示克制占位条，由用户主动点击后再加载图片或在新标签打开。
 */
function SafeMarkdownImage({ src, alt }: { src?: string; alt?: string }) {
  const [loaded, setLoaded] = useState(false);
  const trimmedSrc = src?.trim() ?? '';
  const label = alt?.trim() || trimmedSrc || '外部图片';

  if (!trimmedSrc || !isSafeHttpUrl(trimmedSrc)) {
    return (
      <span
        className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[12.5px]"
        style={{ backgroundColor: 'var(--bg-subtle)', color: 'var(--text-muted)' }}
      >
        <ImageIcon size={12} />
        <span>{label}</span>
      </span>
    );
  }

  if (loaded) {
    return (
      <img
        src={trimmedSrc}
        alt={alt ?? ''}
        loading="lazy"
        referrerPolicy="no-referrer"
        className="my-2 max-w-full rounded-lg"
        style={{ border: '1px solid var(--border-subtle)' }}
      />
    );
  }

  return (
    <span
      data-blocked-remote-image="true"
      className="my-2 inline-flex max-w-full flex-wrap items-center gap-2 rounded-lg px-2.5 py-1.5 text-[12.5px]"
      style={{
        backgroundColor: 'var(--bg-subtle)',
        border: '1px solid var(--border-default)',
        color: 'var(--text-secondary)',
      }}
    >
      <ImageIcon size={13} className="shrink-0" style={{ color: 'var(--text-muted)' }} />
      <span className="truncate max-w-[320px]" title={trimmedSrc}>
        {label}
      </span>
      <button
        type="button"
        onClick={() => setLoaded(true)}
        className="eri-text-action-accent text-[12px] font-medium"
      >
        加载图片
      </button>
      <a
        href={trimmedSrc}
        target="_blank"
        rel="noopener noreferrer"
        className="inline-flex items-center gap-0.5 text-[12px] underline underline-offset-2"
        style={{ color: 'var(--text-muted)' }}
      >
        <span>打开</span>
        <ExternalLink size={11} />
      </a>
    </span>
  );
}

const markdownComponents: Components = {
  p: ({ children }) => (
    <p
      className="my-2.5 text-[15px] leading-[1.75] first:mt-0 last:mb-0"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </p>
  ),
  strong: ({ children }) => (
    <strong className="font-semibold" style={{ color: 'var(--text-primary)' }}>
      {children}
    </strong>
  ),
  em: ({ children }) => (
    <em className="italic" style={{ color: 'var(--text-secondary)' }}>
      {children}
    </em>
  ),
  ul: ({ children }) => (
    <ul
      className="my-2.5 list-disc space-y-1.5 pl-5 text-[15px] leading-[1.75]"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </ul>
  ),
  ol: ({ children }) => (
    <ol
      className="my-2.5 list-decimal space-y-1.5 pl-5 text-[15px] leading-[1.75]"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </ol>
  ),
  li: ({ children }) => <li className="pl-0.5">{children}</li>,
  h1: ({ children }) => (
    <h1
      className="mt-5 mb-2 text-[17px] font-semibold tracking-[-0.015em] first:mt-0"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </h1>
  ),
  h2: ({ children }) => (
    <h2
      className="mt-4 mb-1.5 text-[16px] font-semibold tracking-[-0.01em] first:mt-0"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </h2>
  ),
  h3: ({ children }) => (
    <h3
      className="mt-3.5 mb-1 text-[15px] font-semibold first:mt-0"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </h3>
  ),
  blockquote: ({ children }) => (
    <blockquote
      className="my-3 pl-3.5 text-[14.5px] leading-[1.7]"
      style={{
        borderLeft: '1px solid var(--border-strong)',
        color: 'var(--text-secondary)',
      }}
    >
      {children}
    </blockquote>
  ),
  a: ({ href, children }) => (
    <a
      href={href}
      target="_blank"
      rel="noopener noreferrer"
      className="underline underline-offset-4 transition-colors"
      style={{ color: 'var(--accent-text)' }}
    >
      {children}
    </a>
  ),
  img: ({ src, alt }) => <SafeMarkdownImage src={src} alt={alt} />,
  table: ({ children }) => (
    <div
      className="my-3 overflow-x-auto rounded-lg"
      style={{ border: '1px solid var(--border-default)' }}
    >
      <table className="w-full border-collapse text-left text-[13.5px]">{children}</table>
    </div>
  ),
  th: ({ children }) => (
    <th
      className="px-3 py-2 font-medium"
      style={{
        backgroundColor: 'var(--bg-subtle)',
        borderBottom: '1px solid var(--border-default)',
        color: 'var(--text-secondary)',
      }}
    >
      {children}
    </th>
  ),
  td: ({ children }) => (
    <td
      className="px-3 py-2 tabular-nums"
      style={{
        borderBottom: '1px solid var(--border-subtle)',
        color: 'var(--text-primary)',
      }}
    >
      {children}
    </td>
  ),
  pre: ({ children }) => {
    let language = 'code';
    if (isValidElement<{ className?: string; children?: ReactNode }>(children)) {
      const cls = children.props.className ?? '';
      const match = /language-([\w-]+)/.exec(cls);
      if (match) {
        language = match[1];
      }
    }
    const rawCode = extractTextFromChildren(children);
    return <EditorialCodeBlock code={rawCode} language={language} />;
  },
  code: ({ children }) => (
    <code
      className="rounded px-1.5 py-[1.5px] font-mono text-[13px]"
      style={{
        backgroundColor: 'var(--bg-subtle)',
        color: 'var(--text-primary)',
      }}
    >
      {children}
    </code>
  ),
};

/*
 * 不再对正文设置 68ch 宽度上限：720px 主列下 15px 中文约 46 字/行，阅读舒适；
 * 段落、代码块、Diff 卡片、UNKNOWN 卡片与输入框共享同一条 720px 右边线。
 */
export const MarkdownContent = memo(function MarkdownContent({ content }: { content: string }) {
  return (
    <div className="w-full min-w-0 break-words">
      <ReactMarkdown remarkPlugins={REMARK_PLUGINS} components={markdownComponents}>
        {content}
      </ReactMarkdown>
    </div>
  );
});

const thinkingMarkdownComponents: Components = {
  p: ({ children }) => (
    <p
      className="mb-2 text-[13.5px] leading-[1.7] last:mb-0"
      style={{ color: 'var(--text-secondary)' }}
    >
      {children}
    </p>
  ),
  strong: ({ children }) => (
    <strong className="font-semibold" style={{ color: 'var(--text-primary)' }}>
      {children}
    </strong>
  ),
  em: ({ children }) => <em className="italic">{children}</em>,
  h1: ({ children }) => (
    <div
      className="mb-1 mt-2.5 text-[13.5px] font-semibold first:mt-0"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </div>
  ),
  h2: ({ children }) => (
    <div
      className="mb-1 mt-2.5 text-[13.5px] font-semibold first:mt-0"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </div>
  ),
  h3: ({ children }) => (
    <div
      className="mb-1 mt-2 text-[13.5px] font-semibold first:mt-0"
      style={{ color: 'var(--text-primary)' }}
    >
      {children}
    </div>
  ),
  ul: ({ children }) => (
    <ul
      className="my-1.5 list-disc space-y-1 pl-5 text-[13.5px] leading-[1.65]"
      style={{ color: 'var(--text-secondary)' }}
    >
      {children}
    </ul>
  ),
  ol: ({ children }) => (
    <ol
      className="my-1.5 list-decimal space-y-1 pl-5 text-[13.5px] leading-[1.65]"
      style={{ color: 'var(--text-secondary)' }}
    >
      {children}
    </ol>
  ),
  li: ({ children }) => <li>{children}</li>,
  blockquote: ({ children }) => (
    <blockquote
      className="my-1.5 pl-3 text-[13px] leading-[1.65]"
      style={{
        borderLeft: '1px solid var(--border-default)',
        color: 'var(--text-muted)',
      }}
    >
      {children}
    </blockquote>
  ),
  pre: ({ children }) => (
    <pre
      className="my-2 overflow-x-auto rounded-lg px-3 py-2 font-mono text-[12px] leading-[1.6]"
      style={{
        backgroundColor: 'var(--bg-code)',
        border: '1px solid var(--border-subtle)',
        color: 'var(--text-primary)',
      }}
    >
      {children}
    </pre>
  ),
  code: ({ children }) => (
    <code
      className="rounded px-1 py-0.5 font-mono text-[12.5px]"
      style={{
        backgroundColor: 'var(--bg-subtle)',
        color: 'var(--text-primary)',
      }}
    >
      {children}
    </code>
  ),
  a: ({ href, children }) => (
    <a
      href={href}
      target="_blank"
      rel="noopener noreferrer"
      className="underline underline-offset-4 transition-colors"
      style={{ color: 'var(--accent-text)' }}
    >
      {children}
    </a>
  ),
};

export const ThinkingMarkdown = memo(function ThinkingMarkdown({ content }: { content: string }) {
  return (
    <div className="w-full min-w-0 break-words">
      <ReactMarkdown remarkPlugins={REMARK_PLUGINS} components={thinkingMarkdownComponents}>
        {content}
      </ReactMarkdown>
    </div>
  );
});
