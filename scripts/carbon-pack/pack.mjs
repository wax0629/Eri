#!/usr/bin/env node
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import process from 'node:process';
import { fileURLToPath } from 'node:url';
import { selectPrWorktree } from './worktree.mjs';

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const LOCAL_ROOT = path.resolve(SCRIPT_DIR, '..', '..');
const CONFIG_FILE = path.join(SCRIPT_DIR, 'repomix.config.json');
const PROMPT_DIR = path.join(SCRIPT_DIR, 'prompts');

const MAX_BUFFER = 64 * 1024 * 1024;
const SKIP_EXACT = new Set(['web/package-lock.json', 'go.sum', 'coverage.out', 'coverage.html', '.DS_Store']);
const SKIP_EXTS = new Set(['.svg', '.png', '.jpg', '.jpeg', '.ico', '.zip', '.db', '.sqlite', '.sqlite3']);
const BASE_SKIP_PREFIXES = [
  '.worktrees/',
  '.runtime/',
  'assets/',
  'bin/',
  'internal/webui/dist/',
  'web/node_modules/',
  'web/public/brand/',
];
const DIFF_EXCLUDE_PATHSPECS = [
  ':!web/package-lock.json',
  ':!go.sum',
  ':!assets/*',
  ':!web/public/brand/*',
  ':!*.svg',
  ':!*.png',
  ':!*.ico',
  ':!*.zip',
];

function usage() {
  console.log(`carbon-pack — Eri 跨平台 Repomix 打包工具（Windows / macOS / Linux，面向 Gemini 网页端 Carbon 评审）

用法:
  node scripts/carbon-pack/pack.mjs review [target] [options]
  node scripts/carbon-pack/pack.mjs design [paths...] [options]
  node scripts/carbon-pack/pack.mjs scope  <paths...> [options]
  或通过 Taskfile：
  task pack -- review [target] [options]

模式:
  review   打包分支/工作树的完整变更（相对 base 的已提交 + 未提交 diff）+ 变更文件全文（带行号）
           + 默认自动附带「同包非测试兄弟源码」「store 核心定义」「docs/api 契约」
           + 仓库完整目录总览 + Eri Review 审查指令。
           省略 [target] 时，传 --pr 会自动匹配本仓库已注册的工作树，否则使用当前目录。
           显式目录或 worktree 简写（如 pr99）优先。带 --pr 默认输出 review-pr<N>.xml。

  design   打包关键架构/提案设计上下文 + Eri Design 评审指令。
           不传 [paths...] 时默认对全仓做 Tree-sitter 骨架压缩（--compress，默认跳过 *_test.go）；
           传入 [paths...] 时默认打包指定模块的完整源码 + 仓库目录树。

  scope    打包指定目录/文件的完整源码（含测试）+ 仓库目录树，适合定向深挖与重构。

选项:
  --base <ref>          review 基准分支（自动匹配时默认 PR 目标分支，其他情况默认 main）
  --pr <N>              拉取 GitHub PR #N 正文 + 既有 Review 讨论线程（自动清洗 Bot 噪音），
                        并自动展开正文引用的关联 Issue（如 Refs/Closes/契约同步单）
  --issue <N[,M]>       手动指定拉取的 GitHub Issue 编号（支持中英文逗号，如 --issue 5,55,89）
  --extra <p1,p2>       review 时额外附带的未改动参考路径（文件或目录，逗号分隔）
  --minimal             review 模式关闭自动附带兄弟源码与核心契约文件（仅打包变更文件，极限省 Token）
  --no-pr-comments      传 --pr 时只拉 PR 正文，不拉既有评论与行内 Review 线程
  --no-auto-issues      关闭从 PR/Issue 正文自动展开引用 Issue 的功能
  --max-auto-issues <K> 自动展开关联 Issue 数量上限（默认 6）
  --prompt <type>       scope 模式指令：review | design | none（默认 review）
  --compress            开启 Tree-sitter 结构压缩以进一步节省 Carbon 额度
  --full                design 整仓模式关闭压缩（打包全量源码）
  --with-tests          design 模式包含 *_test.go（默认跳过以省额度）
  --style <fmt>         输出格式：xml（默认）或 markdown
  --no-security-check   关闭 Secretlint 扫描（仅在确认被拦截文件为测试假密钥夹具时使用）
  -o, --output <path>   自定义输出文件路径（默认写入 .runtime/repomix/out/）
  --copy                将最终产物复制到系统剪贴板（macOS pbcopy / Windows UTF-8 Set-Clipboard）
  --open                生成后在文件管理器中高亮输出文件（Finder / Windows Explorer）
  -h, --help            显示此帮助

示例:
  task pack -- review --pr 118 --open
  task pack -- review pr99 --pr 99 --open
  task pack -- review --pr 99 --issue 5,55 --open
  task pack -- design --issue 5 --open
  task pack -- scope pkg/core/model --copy`);
}

function die(msg) {
  console.error(`✖ [carbon-pack] ${msg}`);
  process.exit(1);
}

function info(msg) {
  console.log(`==> [carbon-pack] ${msg}`);
}

function toPosix(p) {
  return p.split(path.sep).join('/');
}

function normalizeCsv(raw) {
  return raw.replace(/[，、\s]+/g, ',').replace(/^,+|,+$/g, '');
}

function sanitizeName(raw) {
  return raw
    .replace(/[/: ,\\]+/g, '-')
    .replace(/[^A-Za-z0-9._-]/g, '')
    .replace(/-+/g, '-')
    .replace(/^-+|-+$/g, '');
}

function runCmd(cmd, args, opts = {}) {
  const res = spawnSync(cmd, args, {
    encoding: 'utf8',
    maxBuffer: MAX_BUFFER,
    windowsHide: true,
    ...opts,
  });
  if (res.error) {
    if (res.error.code === 'ENOENT') {
      die(`未找到命令 '${cmd}'，请先安装并确认其在 PATH 中。`);
    }
    die(`执行 '${cmd}' 失败：${res.error.message}`);
  }
  return res;
}

function git(cwd, args, allowFail = false) {
  const res = runCmd('git', ['-c', 'core.quotepath=false', '-C', cwd, ...args]);
  if (res.status !== 0 && !allowFail) {
    die(`git ${args.join(' ')} 执行失败：\n${(res.stderr || res.stdout || '').trim()}`);
  }
  return res;
}

function resolveMainRepoRoot() {
  const res = git(LOCAL_ROOT, ['rev-parse', '--git-common-dir'], true);
  if (res.status === 0) {
    const commonDir = path.resolve(LOCAL_ROOT, res.stdout.trim());
    if (path.basename(commonDir) === '.git') {
      return path.dirname(commonDir);
    }
  }
  return LOCAL_ROOT;
}

const MAIN_REPO_ROOT = resolveMainRepoRoot();
const OUT_DIR = path.join(MAIN_REPO_ROOT, '.runtime', 'repomix', 'out');

function detectGitHubRepo() {
  const res = git(MAIN_REPO_ROOT, ['remote', 'get-url', 'origin'], true);
  if (res.status === 0) {
    const m = res.stdout.trim().match(/github\.com[:/]([^/]+)\/([^/]+?)(?:\.git)?$/);
    if (m) return `${m[1]}/${m[2]}`;
  }
  return 'wax0629/Eri';
}

function isDir(p) {
  try {
    return fs.statSync(p).isDirectory();
  } catch {
    return false;
  }
}

function isFile(p) {
  try {
    return fs.statSync(p).isFile();
  } catch {
    return false;
  }
}

function resolveWorktreeTarget(raw) {
  if (!raw) return process.cwd();
  const directCandidates = [
    path.resolve(raw),
    path.resolve(MAIN_REPO_ROOT, raw),
    path.resolve(MAIN_REPO_ROOT, '.worktrees', raw),
  ];
  for (const c of directCandidates) {
    if (isDir(c)) return fs.realpathSync(c);
  }

  const wtRoot = path.join(MAIN_REPO_ROOT, '.worktrees');
  if (isDir(wtRoot)) {
    const matches = fs
      .readdirSync(wtRoot)
      .filter((name) => name.startsWith(raw) && isDir(path.join(wtRoot, name)))
      .sort();
    if (matches.length === 1) {
      return fs.realpathSync(path.join(wtRoot, matches[0]));
    }
    if (matches.length > 1) {
      console.error(`✖ [carbon-pack] 目标 "${raw}" 匹配到多个 worktree，请写更具体：`);
      for (const m of matches) console.error(`  - ${m}`);
      process.exit(1);
    }
  }
  die(`无法定位目标目录或 worktree：'${raw}'`);
}

function parseArgs(argv) {
  if (argv.length === 0 || ['-h', '--help', 'help'].includes(argv[0])) {
    usage();
    process.exit(0);
  }
  const mode = argv[0];
  if (!['review', 'design', 'scope'].includes(mode)) {
    die(`未知模式 '${mode}'（支持：review / design / scope，使用 --help 查看用法）`);
  }

  const opts = {
    mode,
    baseRef: '',
    prNum: '',
    issueList: '',
    extraPaths: '',
    minimal: false,
    noPrComments: false,
    noAutoIssues: false,
    maxAutoIssues: 6,
    scopePrompt: 'review',
    compressFlag: 'auto',
    fullFlag: false,
    withTests: false,
    style: 'xml',
    noSecurityCheck: false,
    customOut: '',
    doCopy: false,
    doOpen: false,
    positional: [],
  };

  let i = 1;
  const needVal = (flag) => {
    if (i + 1 >= argv.length) die(`${flag} 需要参数`);
    return argv[++i];
  };

  for (; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === '--') {
      opts.positional.push(...argv.slice(i + 1));
      break;
    }
    if (arg === '-h' || arg === '--help') {
      usage();
      process.exit(0);
    } else if (arg === '--base') {
      opts.baseRef = needVal(arg);
    } else if (arg.startsWith('--base=')) {
      opts.baseRef = arg.slice('--base='.length);
    } else if (arg === '--pr') {
      opts.prNum = needVal(arg).replace(/^#/, '');
    } else if (arg.startsWith('--pr=')) {
      opts.prNum = arg.slice('--pr='.length).replace(/^#/, '');
    } else if (arg === '--issue' || arg === '--issues') {
      opts.issueList = normalizeCsv(needVal(arg));
    } else if (arg.startsWith('--issue=') || arg.startsWith('--issues=')) {
      opts.issueList = normalizeCsv(arg.slice(arg.indexOf('=') + 1));
    } else if (arg === '--extra') {
      opts.extraPaths = normalizeCsv(needVal(arg));
    } else if (arg.startsWith('--extra=')) {
      opts.extraPaths = normalizeCsv(arg.slice('--extra='.length));
    } else if (arg === '--minimal' || arg === '--no-siblings') {
      opts.minimal = true;
    } else if (arg === '--no-pr-comments') {
      opts.noPrComments = true;
    } else if (arg === '--no-auto-issues') {
      opts.noAutoIssues = true;
    } else if (arg === '--max-auto-issues') {
      opts.maxAutoIssues = Number.parseInt(needVal(arg), 10);
    } else if (arg.startsWith('--max-auto-issues=')) {
      opts.maxAutoIssues = Number.parseInt(arg.slice('--max-auto-issues='.length), 10);
    } else if (arg === '--prompt') {
      opts.scopePrompt = needVal(arg);
    } else if (arg.startsWith('--prompt=')) {
      opts.scopePrompt = arg.slice('--prompt='.length);
    } else if (arg === '--compress') {
      opts.compressFlag = 'on';
    } else if (arg === '--full') {
      opts.fullFlag = true;
      opts.compressFlag = 'off';
    } else if (arg === '--with-tests') {
      opts.withTests = true;
    } else if (arg === '--style') {
      opts.style = needVal(arg);
    } else if (arg.startsWith('--style=')) {
      opts.style = arg.slice('--style='.length);
    } else if (arg === '--no-security-check') {
      opts.noSecurityCheck = true;
    } else if (arg === '-o' || arg === '--output') {
      opts.customOut = needVal(arg);
    } else if (arg.startsWith('-o=') || arg.startsWith('--output=')) {
      opts.customOut = arg.slice(arg.indexOf('=') + 1);
    } else if (arg === '--copy') {
      opts.doCopy = true;
    } else if (arg === '--open') {
      opts.doOpen = true;
    } else if (arg.startsWith('-')) {
      die(`未知选项 '${arg}'（使用 --help 查看用法）`);
    } else {
      opts.positional.push(arg);
    }
  }

  if (opts.style !== 'xml' && opts.style !== 'markdown') {
    die('--style 仅支持 xml 或 markdown');
  }
  if (!Number.isInteger(opts.maxAutoIssues) || opts.maxAutoIssues < 0) {
    die('--max-auto-issues 必须为非负整数');
  }
  if (opts.prNum && !/^\d+$/.test(opts.prNum)) {
    die(`--pr 编号无效：'${opts.prNum}'`);
  }
  return opts;
}

function listAllGitFiles(baseDir) {
  const files = new Set();
  for (const args of [['ls-files'], ['ls-files', '--others', '--exclude-standard']]) {
    const out = git(baseDir, args).stdout;
    for (const line of out.split(/\r?\n/)) {
      const trimmed = line.trim();
      if (trimmed) files.add(trimmed);
    }
  }
  return [...files].sort();
}

function isAllowedFile(baseDir, rel, { includeTests, skipMeta }) {
  if (SKIP_EXACT.has(rel)) return false;
  const prefixes = skipMeta
    ? [...BASE_SKIP_PREFIXES, '.agents/', 'web/src/mock/', 'scripts/carbon-pack/']
    : BASE_SKIP_PREFIXES;
  if (prefixes.some((p) => rel.startsWith(p))) return false;
  const low = rel.toLowerCase();
  for (const ext of SKIP_EXTS) {
    if (low.endsWith(ext)) return false;
  }
  if (rel.endsWith('_gen.go') || rel.endsWith('.pb.go')) return false;
  if (!includeTests && (rel.endsWith('_test.go') || rel.endsWith('.test.ts') || rel.endsWith('.test.tsx'))) {
    return false;
  }
  return isFile(path.join(baseDir, rel));
}

function expandPathsInDir(baseDir, rawPaths, { includeTests, skipMeta }) {
  const allGitFiles = listAllGitFiles(baseDir);
  const selected = [];
  const seen = new Set();

  const add = (rel) => {
    const posix = toPosix(rel);
    if (!seen.has(posix) && isAllowedFile(baseDir, posix, { includeTests, skipMeta })) {
      seen.add(posix);
      selected.push(posix);
    }
  };

  for (const raw of rawPaths) {
    const trimmed = raw.trim().replace(/[\\/]+$/, '');
    if (!trimmed) continue;
    const full = path.resolve(baseDir, trimmed);
    if (isFile(full)) {
      add(path.relative(baseDir, full));
    } else if (isDir(full)) {
      const relDir = toPosix(path.relative(baseDir, full));
      const prefix = relDir === '' || relDir === '.' ? '' : `${relDir}/`;
      for (const f of allGitFiles) {
        if (!prefix || f.startsWith(prefix)) add(f);
      }
    } else {
      console.error(`WARN: 路径不存在，已跳过：${trimmed}`);
    }
  }
  return selected;
}

function collectReviewContextFiles(baseDir, changedFiles, minimal) {
  if (minimal) return { files: [], autoSiblings: 0, autoAnchors: [] };

  const allGitFiles = listAllGitFiles(baseDir);
  const seen = new Set(changedFiles);
  const siblings = [];
  const anchors = [];

  const isNonTestSource = (rel) => {
    if (rel.endsWith('_test.go') || rel.endsWith('.test.ts') || rel.endsWith('.test.tsx')) return false;
    if (rel.endsWith('_gen.go') || rel.endsWith('.pb.go')) return false;
    return rel.endsWith('.go') || rel.endsWith('.ts') || rel.endsWith('.tsx');
  };

  const touchedDirs = new Set();
  for (const f of changedFiles) {
    if (f.endsWith('.go') || f.endsWith('.ts') || f.endsWith('.tsx')) {
      const d = path.posix.dirname(f);
      if (d && d !== '.') touchedDirs.add(d);
    }
  }

  for (const rel of allGitFiles) {
    if (seen.has(rel)) continue;
    if (touchedDirs.has(path.posix.dirname(rel)) && isNonTestSource(rel) && isFile(path.join(baseDir, rel))) {
      seen.add(rel);
      siblings.push(rel);
    }
  }

  const touchesBackend = changedFiles.some(
    (f) =>
      f.startsWith('pkg/core/') ||
      f.startsWith('pkg/tools/') ||
      f.startsWith('pkg/modules/') ||
      f.startsWith('internal/'),
  );
  const touchesApiSurface = changedFiles.some(
    (f) =>
      f.startsWith('pkg/core/') ||
      f.startsWith('internal/server/') ||
      f.startsWith('internal/cli/') ||
      f.startsWith('web/src/api/'),
  );

  const anchorCandidates = [];
  if (touchesBackend) {
    anchorCandidates.push('pkg/core/store/schema.go', 'pkg/core/store/store.go');
  }
  if (touchesApiSurface) {
    for (const rel of allGitFiles) {
      if (rel.startsWith('docs/api/') && rel.endsWith('.md')) {
        anchorCandidates.push(rel);
      }
    }
  }

  for (const rel of anchorCandidates) {
    if (!seen.has(rel) && isFile(path.join(baseDir, rel))) {
      seen.add(rel);
      anchors.push(rel);
    }
  }

  return { files: [...siblings, ...anchors], autoSiblings: siblings.length, autoAnchors: anchors };
}

function resolveRepomixInvocation() {
  const execDir = path.dirname(process.execPath);
  const directBins = [
    process.env.APPDATA && path.join(process.env.APPDATA, 'npm', 'node_modules', 'repomix', 'bin', 'repomix.cjs'),
    process.env.npm_config_prefix &&
      path.join(process.env.npm_config_prefix, 'lib', 'node_modules', 'repomix', 'bin', 'repomix.cjs'),
    process.env.npm_config_prefix &&
      path.join(process.env.npm_config_prefix, 'node_modules', 'repomix', 'bin', 'repomix.cjs'),
    path.join(execDir, 'node_modules', 'repomix', 'bin', 'repomix.cjs'),
    path.resolve(execDir, '..', 'lib', 'node_modules', 'repomix', 'bin', 'repomix.cjs'),
    '/usr/local/lib/node_modules/repomix/bin/repomix.cjs',
    '/opt/homebrew/lib/node_modules/repomix/bin/repomix.cjs',
  ].filter(Boolean);

  for (const binPath of directBins) {
    if (isFile(binPath)) {
      return { cmd: process.execPath, prefixArgs: [binPath], shell: false, label: 'repomix' };
    }
  }

  // Fallback directly to Node's bundled npx-cli.js so Windows never hits cmd.exe CVE-2024-27980 EINVAL
  const npxBins = [
    path.join(execDir, 'node_modules', 'npm', 'bin', 'npx-cli.js'),
    path.resolve(execDir, '..', 'lib', 'node_modules', 'npm', 'bin', 'npx-cli.js'),
  ];
  for (const npxCli of npxBins) {
    if (isFile(npxCli)) {
      return { cmd: process.execPath, prefixArgs: [npxCli, '--yes', 'repomix'], shell: false, label: 'npx repomix' };
    }
  }

  return {
    cmd: process.platform === 'win32' ? 'npx.cmd' : 'npx',
    prefixArgs: ['--yes', 'repomix'],
    shell: process.platform === 'win32',
    label: 'npx repomix',
  };
}

function buildRepoOverviewTree(baseDir, style) {
  const out = git(baseDir, ['ls-files']).stdout;
  const skipPrefixes = ['.worktrees/', '.runtime/', 'assets/', 'web/public/brand/', '.agents/'];
  const files = out
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter((f) => f && f !== 'web/package-lock.json' && !skipPrefixes.some((p) => f.startsWith(p)))
    .sort();
  if (files.length === 0) return '';
  if (style === 'xml') {
    return `<repository_overview_tree>\n${files.join('\n')}\n</repository_overview_tree>`;
  }
  return `# Repository Overview Tree\n\`\`\`text\n${files.join('\n')}\n\`\`\``;
}

function findBlockedFiles(expectedList, bundlePath, style) {
  const content = fs.readFileSync(bundlePath, 'utf8');
  const packed = new Set();
  const re = style === 'xml' ? /^<file path="([^"]+)">/gm : /^## File: (.+)$/gm;
  let m;
  while ((m = re.exec(content)) !== null) {
    packed.add(toPosix(m[1]));
  }
  return expectedList.filter((f) => !packed.has(f));
}

function cleanBotMarkdown(text) {
  if (!text) return '';
  let t = text.replace(/<!--[\s\S]*?-->/g, '');
  t = t.replace(
    /<details>\s*<summary>[^<]*(?:Prompt (?:for AI Agents|to fix all issues)|Review info|Run configuration|Commits|Files selected)[\s\S]*?<\/details>/gi,
    '',
  );
  t = t.replace(/<picture>[\s\S]*?<\/picture>/gi, '');
  t = t.replace(/<img\b[^>]*>/gi, '');
  t = t.replace(/^\s*-\s*\[[ xX]\]\s*Ask CodeRabbit to fix.*$/gm, '');
  t = t.replace(/\n{3,}/g, '\n\n').trim();
  return t;
}

function extractIssueNums(text, selfNum) {
  const found = [];
  const seen = new Set();
  const re = /(?<![A-Za-z0-9_/])#(\d{1,6})\b/g;
  let m;
  while ((m = re.exec(text || '')) !== null) {
    const n = Number.parseInt(m[1], 10);
    if (n !== selfNum && !seen.has(n)) {
      seen.add(n);
      found.push(n);
    }
  }
  return found;
}

function fetchPrAndReviews(ghRepo, prNum, style, noPrComments) {
  const [owner, name] = ghRepo.split('/');
  info(`拉取 GitHub PR #${prNum} 正文与 Review 讨论线程...`);
  const query = `
query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      number
      title
      state
      baseRefName
      headRefName
      headRefOid
      isCrossRepository
      url
      body
      comments(first: 40) {
        nodes {
          author { login }
          createdAt
          body
        }
      }
      reviews(first: 30) {
        nodes {
          author { login }
          state
          createdAt
          body
        }
      }
      reviewThreads(first: 60) {
        nodes {
          isResolved
          isOutdated
          path
          line
          originalLine
          comments(first: 15) {
            nodes {
              author { login }
              createdAt
              body
            }
          }
        }
      }
    }
  }
}`;
  const res = runCmd(
    'gh',
    ['api', 'graphql', '-f', `query=${query}`, '-f', `owner=${owner}`, '-f', `name=${name}`, '-F', `number=${prNum}`],
    { cwd: MAIN_REPO_ROOT },
  );
  if (res.status !== 0) {
    die(`拉取 GitHub PR #${prNum} 失败，请检查网络或 gh 登录状态：\n${(res.stderr || '').trim()}`);
  }

  const raw = JSON.parse(res.stdout);
  const pr = raw?.data?.repository?.pullRequest;
  if (!pr) die(`未找到 GitHub PR #${prNum}`);

  const num = Number(pr.number);
  const title = pr.title || '';
  const state = pr.state || '';
  const baseRef = pr.baseRefName || '';
  const headRef = pr.headRefName || '';
  const url = pr.url || '';
  const body = (pr.body || '').trim();
  const prRefs = extractIssueNums(`${title}\n${body}`, num);

  const sections = [];
  if (style === 'xml') {
    sections.push(
      `<github_pr number="${num}" state="${state}" base="${baseRef}" head="${headRef}" url="${url}">\n# PR #${num}: ${title}\n\n${body}\n</github_pr>`,
    );
  } else {
    sections.push(
      `# GitHub PR #${num}: ${title}\n\n- State: ${state} | Branch: \`${headRef}\` -> \`${baseRef}\` | URL: ${url}\n\n${body}`,
    );
  }

  const keptComments = [];
  const keptThreads = [];

  if (!noPrComments) {
    for (const c of pr.comments?.nodes || []) {
      const author = c.author?.login || 'unknown';
      const cbody = (c.body || '').trim();
      if (!cbody) continue;
      if (/^(?:\/\w+(?:\s+-\w+)?|@coderabbitai\s+\w+)\s*$/i.test(cbody)) continue;
      if (author.toLowerCase() === 'coderabbitai' && cbody.includes('summarize by coderabbit.ai')) continue;
      let cleaned = cleanBotMarkdown(cbody);
      if (!cleaned) continue;
      if (cleaned.length > 6000 && ['github-actions', 'coderabbitai'].includes(author.toLowerCase())) {
        cleaned = `${cleaned.slice(0, 6000)}\n... [truncated long bot comment]`;
      }
      keptComments.push({ author, createdAt: (c.createdAt || '').slice(0, 19), body: cleaned });
    }

    for (const th of pr.reviewThreads?.nodes || []) {
      const nodes = th.comments?.nodes || [];
      if (nodes.length === 0) continue;
      const entries = [];
      for (const cn of nodes) {
        const author = cn.author?.login || 'unknown';
        let cleaned = cleanBotMarkdown(cn.body || '');
        if (!cleaned) continue;
        if (cleaned.length > 3500 && ['github-actions', 'coderabbitai'].includes(author.toLowerCase())) {
          cleaned = `${cleaned.slice(0, 3500)}\n... [truncated]`;
        }
        entries.push({ author, createdAt: (cn.createdAt || '').slice(0, 19), body: cleaned });
        if (!['coderabbitai', 'github-actions'].includes(author.toLowerCase())) {
          for (const refN of extractIssueNums(cleaned, num)) {
            if (!prRefs.includes(refN)) prRefs.push(refN);
          }
        }
      }
      if (entries.length > 0) {
        keptThreads.push({
          path: th.path || '',
          line: th.line || th.originalLine || '',
          isResolved: Boolean(th.isResolved),
          isOutdated: Boolean(th.isOutdated),
          comments: entries,
        });
      }
    }

    for (const rv of pr.reviews?.nodes || []) {
      const author = rv.author?.login || 'unknown';
      if (author.toLowerCase() === 'coderabbitai') continue;
      const cleaned = cleanBotMarkdown(rv.body || '');
      if (!cleaned) continue;
      keptComments.push({
        author: `${author} (review:${rv.state || ''})`,
        createdAt: (rv.createdAt || '').slice(0, 19),
        body: cleaned,
      });
    }

    if (keptComments.length > 0 || keptThreads.length > 0) {
      if (style === 'xml') {
        const lines = [
          `<github_pr_reviews pr="${num}" comments="${keptComments.length}" inline_threads="${keptThreads.length}">`,
        ];
        if (keptComments.length > 0) {
          lines.push('<pr_comments>');
          for (const c of keptComments) {
            lines.push(`<comment author="${c.author}" at="${c.createdAt}">\n${c.body}\n</comment>`);
          }
          lines.push('</pr_comments>');
        }
        if (keptThreads.length > 0) {
          lines.push('<inline_review_threads>');
          for (const th of keptThreads) {
            const status = th.isResolved ? 'resolved' : th.isOutdated ? 'outdated' : 'open';
            lines.push(`<thread path="${th.path}" line="${th.line}" status="${status}">`);
            for (const cn of th.comments) {
              lines.push(`<reply author="${cn.author}" at="${cn.createdAt}">\n${cn.body}\n</reply>`);
            }
            lines.push('</thread>');
          }
          lines.push('</inline_review_threads>');
        }
        lines.push('</github_pr_reviews>');
        sections.push(lines.join('\n'));
      } else {
        const lines = [`# GitHub PR #${num} Existing Reviews & Discussions`];
        for (const c of keptComments) {
          lines.push(`\n## Comment by @${c.author} (${c.createdAt})\n${c.body}`);
        }
        for (const th of keptThreads) {
          const status = th.isResolved ? 'resolved' : th.isOutdated ? 'outdated' : 'open';
          lines.push(`\n## Thread \`${th.path}:${th.line}\` [${status}]`);
          for (const cn of th.comments) {
            lines.push(`### @${cn.author} (${cn.createdAt})\n${cn.body}`);
          }
        }
        sections.push(lines.join('\n'));
      }
    }
  }

  return {
    text: sections.join('\n\n'),
    discoveredRefs: prRefs,
    headRef,
    headOid: pr.headRefOid,
    crossRepo: pr.isCrossRepository,
    baseRef,
    prComments: keptComments.length,
    prThreads: keptThreads.length,
  };
}

function fetchIssuesAll(ghRepo, explicitCsv, discoveredRefs, { allowAuto, maxAuto, selfPr, style }) {
  const explicitNums = [];
  for (const tok of explicitCsv.split(',')) {
    const clean = tok.trim().replace(/^#/, '');
    if (/^\d+$/.test(clean)) {
      const n = Number.parseInt(clean, 10);
      if (!explicitNums.includes(n)) explicitNums.push(n);
    }
  }

  const autoCandidates = [];
  if (allowAuto) {
    for (const n of discoveredRefs) {
      if (n !== selfPr && !explicitNums.includes(n) && !autoCandidates.includes(n)) {
        autoCandidates.push(n);
      }
    }
  }

  if (explicitNums.length === 0 && autoCandidates.length === 0) {
    return { text: '', explicit: [], auto: [] };
  }

  const fetchOne = (n) => {
    const res = runCmd('gh', ['api', `/repos/${ghRepo}/issues/${n}`], { cwd: MAIN_REPO_ROOT });
    if (res.status !== 0) return { status: 'error', data: null };
    const data = JSON.parse(res.stdout);
    if (Object.prototype.hasOwnProperty.call(data, 'pull_request')) {
      return { status: 'is_pr', data: null };
    }
    return { status: 'ok', data };
  };

  const extractContractRefs = (body) => {
    const refs = [];
    for (const line of (body || '').split(/\r?\n/)) {
      if (/(?:取代|已废弃|superseded)/i.test(line)) continue;
      if (/(?:父基线|基线|契约|同步|前置|依赖|Refs|Closes|Related|对齐)/i.test(line)) {
        for (const n of extractIssueNums(line, -1)) {
          if (!refs.includes(n)) refs.push(n);
        }
      }
    }
    return refs;
  };

  const formatIssue = (data, source) => {
    const num = data.number;
    const title = data.title || '';
    const state = (data.state || '').toUpperCase();
    const url = data.html_url || '';
    const body = (data.body || '').trim();
    if (style === 'xml') {
      return `<github_issue number="${num}" state="${state}" source="${source}" url="${url}">\n# Issue #${num}: ${title}\n\n${body}\n</github_issue>`;
    }
    return `# GitHub Issue #${num}: ${title} (${source})\n\n- State: ${state} | URL: ${url}\n\n${body}`;
  };

  const sections = [];
  const fetchedIds = new Set();
  const fetchedExplicit = [];
  const fetchedAuto = [];

  for (const n of explicitNums) {
    info(`拉取指定 GitHub Issue #${n}...`);
    const { status, data } = fetchOne(n);
    if (status !== 'ok') {
      console.error(`WARN: 无法拉取 Issue #${n}（状态：${status}），已跳过。`);
      continue;
    }
    fetchedIds.add(n);
    fetchedExplicit.push(n);
    sections.push(formatIssue(data, 'explicit'));
    if (allowAuto) {
      for (const hop of extractContractRefs(data.body || '')) {
        if (hop !== selfPr && !fetchedIds.has(hop) && !explicitNums.includes(hop) && !autoCandidates.includes(hop)) {
          autoCandidates.push(hop);
        }
      }
    }
  }

  if (allowAuto && maxAuto > 0) {
    for (const n of autoCandidates) {
      if (fetchedAuto.length >= maxAuto) break;
      if (fetchedIds.has(n) || n === selfPr) continue;
      const { status, data } = fetchOne(n);
      if (status === 'ok') {
        info(`自动展开关联 Issue #${n}（${(data.title || '').slice(0, 42)}）...`);
        fetchedIds.add(n);
        fetchedAuto.push(n);
        sections.push(formatIssue(data, 'auto-referenced'));
      }
    }
  }

  return { text: sections.join('\n\n'), explicit: fetchedExplicit, auto: fetchedAuto };
}

function injectExtraSections(bundlePath, extraSections, style) {
  const extra = extraSections.filter(Boolean).join('\n\n').trim();
  if (!extra) return;
  const content = fs.readFileSync(bundlePath, 'utf8');
  const marker = style === 'xml' ? '\n<instruction>\n' : '\n# Instruction\n';
  const idx = content.lastIndexOf(marker);
  const updated =
    idx !== -1
      ? `${content.slice(0, idx)}\n\n${extra}\n${content.slice(idx)}`
      : `${content.trimEnd()}\n\n${extra}\n`;
  fs.writeFileSync(bundlePath, updated, 'utf8');
}

function copyFileToClipboard(filePath) {
  if (process.platform === 'darwin') {
    const res = spawnSync('pbcopy', [], { input: fs.readFileSync(filePath, 'utf8'), encoding: 'utf8' });
    return res.status === 0;
  }
  if (process.platform === 'win32') {
    // Use PowerShell UTF-8 ReadAllText + Set-Clipboard so Chinese text never garbles (unlike clip.exe)
    const ps = 'Set-Clipboard -Value ([System.IO.File]::ReadAllText($env:CARBON_PACK_FILE, [System.Text.Encoding]::UTF8))';
    const res = spawnSync('powershell.exe', ['-NoProfile', '-NonInteractive', '-Command', ps], {
      env: { ...process.env, CARBON_PACK_FILE: path.win32.resolve(filePath) },
      windowsHide: true,
    });
    return res.status === 0;
  }
  const content = fs.readFileSync(filePath, 'utf8');
  for (const [cmd, args] of [
    ['wl-copy', []],
    ['xclip', ['-selection', 'clipboard']],
    ['xsel', ['--clipboard', '--input']],
  ]) {
    const res = spawnSync(cmd, args, { input: content, encoding: 'utf8' });
    if (!res.error && res.status === 0) return true;
  }
  return false;
}

function revealInFileManager(filePath) {
  if (process.platform === 'darwin') {
    const res = spawnSync('open', ['-R', filePath]);
    return !res.error && res.status === 0;
  }
  if (process.platform === 'win32') {
    // explorer.exe often exits with code 1 even when opening successfully; only check spawn error
    const winPath = path.win32.resolve(filePath);
    const res = spawnSync('explorer.exe', [`/select,${winPath}`], { windowsHide: false });
    return !res.error;
  }
  const res = spawnSync('xdg-open', [path.dirname(filePath)]);
  return !res.error && res.status === 0;
}

function printFinalSummary(bundlePath, blocked, noSec, stats) {
  const text = fs.readFileSync(bundlePath, 'utf8');
  const sizeBytes = fs.statSync(bundlePath).size;
  const lines = text.split('\n').length;
  const estTokens = Math.ceil(text.length / 3.2);
  let rel = bundlePath;
  try {
    const r = path.relative(MAIN_REPO_ROOT, bundlePath);
    if (r && !r.startsWith('..')) rel = toPosix(r);
  } catch {
    // keep absolute
  }
  const sizeStr =
    sizeBytes < 1024 * 1024
      ? `${(sizeBytes / 1024).toFixed(1)} KB`
      : `${(sizeBytes / (1024 * 1024)).toFixed(2)} MB`;

  let secStatus = '已通过 Repomix Secretlint 敏感信息检查';
  if (noSec) {
    secStatus = '已按用户参数跳过 Secretlint 检查（请自行确认无真实密钥）';
  } else if (blocked.length > 0) {
    secStatus = `Secretlint 拦截并剔除了 ${blocked.length} 个疑似含敏感信息的文件`;
  }

  console.log('');
  console.log(`✓ [carbon-pack] 打包完成（${secStatus}）`);
  console.log(`  输出文件 : ${rel}`);
  console.log(`  绝对路径 : ${bundlePath}`);
  console.log(`  体积规模 : ${sizeStr} | ${lines.toLocaleString('en-US')} 行 | 约 ~${estTokens.toLocaleString('en-US')} tokens（含 diff/PR线程/Issue）`);

  const extras = [];
  if (stats.autoSiblings > 0) extras.push(`同包非测试兄弟源码 ${stats.autoSiblings} 个`);
  if (stats.autoAnchors.length > 0) {
    const preview = stats.autoAnchors.slice(0, 3).join(', ') + (stats.autoAnchors.length > 3 ? '...' : '');
    extras.push(`契约锚点 ${stats.autoAnchors.length} 个（${preview}）`);
  }
  if (stats.prThreads > 0 || stats.prComments > 0) {
    extras.push(`PR 讨论 ${stats.prComments} 条 + 行内线程 ${stats.prThreads} 个`);
  }
  if (stats.issuesExplicit.length > 0) {
    extras.push(`指定 Issue ${stats.issuesExplicit.map((n) => `#${n}`).join(',')}`);
  }
  if (stats.issuesAuto.length > 0) {
    extras.push(`自动展开关联 Issue ${stats.issuesAuto.map((n) => `#${n}`).join(',')}`);
  }
  if (extras.length > 0) {
    console.log(`  自动补齐 : ${extras.join(' | ')}`);
  }

  if (blocked.length > 0) {
    console.log('  ⚠️ 被拦截文件（已同步从源码与 diff 中剔除）:');
    for (const b of blocked) console.log(`    - ${b}`);
    console.log('    若确认仅为测试假密钥夹具，可追加 --no-security-check 重新打包。');
  }
  if (estTokens > 220000) {
    console.log('  ⚠️ 提示  : 体积偏大，可加 --minimal 或 --compress 以节省 Carbon 算力额度');
  }
  console.log('  使用方法 : 直接将该文件拖入 Gemini 网页端（gemini.google.com）Carbon 对话，发送“按附件里的 instruction 开始深度评审”即可。');
}

function main() {
  const opts = parseArgs(process.argv.slice(2));
  const ext = opts.style === 'xml' ? 'xml' : 'md';
  const ghRepo = detectGitHubRepo();
  let prRes;

  let targetDir = '';
  let promptFile = '';
  let outFile = '';
  let fileList = [];
  const repomixExtraArgs = [];
  let tipMsg = '';
  let reviewMeta = null;

  const stats = {
    autoSiblings: 0,
    autoAnchors: [],
    prComments: 0,
    prThreads: 0,
    issuesExplicit: [],
    issuesAuto: [],
  };

  if (opts.mode === 'review') {
    if (opts.positional.length > 1) {
      die('review 模式最多接受 1 个目标目录/worktree 参数（额外参考文件请用 --extra）');
    }
    if (opts.prNum && !opts.positional.length) {
      prRes = fetchPrAndReviews(ghRepo, opts.prNum, opts.style, opts.noPrComments);
      const list = git(MAIN_REPO_ROOT, ['worktree', 'list', '--porcelain', '-z']).stdout;
      const match = selectPrWorktree(list, prRes);
      if (!match || !isDir(match.path)) {
        die(`无法唯一定位 PR #${opts.prNum}（${prRes.headRef}）的本地工作树。请用 git worktree list 核对后显式指定 review <目录> --pr ${opts.prNum}。`);
      }
      targetDir = match.path;
      info(`PR #${opts.prNum} 匹配工作树：${targetDir}`);
      if (match.oid !== prRes.headOid) {
        console.warn(`⚠ 本地 HEAD ${match.oid.slice(0, 12)} 与 PR HEAD ${prRes.headOid.slice(0, 12)} 不同，将打包本地版本及未提交修改。`);
      }
    } else {
      targetDir = resolveWorktreeTarget(opts.positional[0] || '');
    }
    if (git(targetDir, ['rev-parse', '--is-inside-work-tree'], true).status !== 0) {
      die(`目标不在 Git 仓库中：${targetDir}`);
    }

    promptFile = path.join(PROMPT_DIR, 'review.md');
    const branchName = git(targetDir, ['rev-parse', '--abbrev-ref', 'HEAD']).stdout.trim();
    const dirBase = path.basename(targetDir);

    let baseRef = opts.baseRef || prRes?.baseRef || 'main';
    if (git(targetDir, ['rev-parse', '--verify', baseRef], true).status !== 0) {
      if (git(targetDir, ['rev-parse', '--verify', `origin/${baseRef}`], true).status === 0) {
        baseRef = `origin/${baseRef}`;
      } else {
        die(`找不到基准分支 '${baseRef}'，请通过 --base 指定。`);
      }
    }

    const mergeBase = git(targetDir, ['merge-base', baseRef, 'HEAD']).stdout.trim();
    const commitLog = git(targetDir, ['log', '--oneline', '--stat', `${mergeBase}..HEAD`]).stdout.trim();

    const changedSet = new Set();
    for (const args of [
      ['diff', '--name-only', '--diff-filter=ACMRT', mergeBase, 'HEAD'],
      ['diff', '--name-only', '--diff-filter=ACMRT', 'HEAD'],
      ['ls-files', '--others', '--exclude-standard'],
    ]) {
      for (const line of git(targetDir, args).stdout.split(/\r?\n/)) {
        const f = line.trim();
        if (f) changedSet.add(f);
      }
    }
    const rawChanged = [...changedSet].sort();

    const hasAnyDiff =
      rawChanged.length > 0 ||
      git(targetDir, ['diff', '--name-only', mergeBase, 'HEAD']).stdout.trim().length > 0 ||
      git(targetDir, ['diff', '--name-only', 'HEAD']).stdout.trim().length > 0;

    if (!hasAnyDiff) {
      console.error(`✖ [carbon-pack] 目标 "${dirBase}"（分支 ${branchName}）相对 ${baseRef} 没有任何已提交或未提交改动。`);
      const wtRoot = path.join(MAIN_REPO_ROOT, '.worktrees');
      if (isDir(wtRoot)) {
        const wts = fs.readdirSync(wtRoot).filter((n) => isDir(path.join(wtRoot, n))).sort();
        if (wts.length > 0) {
          console.error('  当前可用 worktree：');
          for (const w of wts) console.error(`    - ${w}`);
          console.error(`  示例：task pack -- review ${wts[0]} --open`);
        }
      }
      process.exit(1);
    }

    const autoCtx = collectReviewContextFiles(targetDir, rawChanged, opts.minimal);
    stats.autoSiblings = autoCtx.autoSiblings;
    stats.autoAnchors = autoCtx.autoAnchors;

    const candidates = [];
    if (isFile(path.join(targetDir, 'AGENTS.md'))) candidates.push('AGENTS.md');
    if (isFile(path.join(targetDir, 'go.mod'))) candidates.push('go.mod');
    candidates.push(...rawChanged, ...autoCtx.files);
    if (opts.extraPaths) {
      for (const ep of opts.extraPaths.split(',')) {
        if (ep.trim()) candidates.push(ep.trim());
      }
    }

    fileList = expandPathsInDir(targetDir, candidates, { includeTests: true, skipMeta: false });
    if (fileList.length === 0) {
      die('过滤后没有可打包的文件（可能只有删除或被忽略的资源文件）。');
    }

    const prMatch = !opts.prNum && dirBase.match(/^pr(\d+)-/);
    if (prMatch) {
      tipMsg = `提示：检测到这是 PR #${prMatch[1]} 工作树，下次可加 --pr ${prMatch[1]} 自动拉取 PR 描述、既有 Review 线程与关联 Issue。`;
    }

    if (opts.compressFlag === 'on') repomixExtraArgs.push('--compress');
    const slug = opts.prNum ? `pr${opts.prNum}` : sanitizeName(dirBase) || sanitizeName(branchName) || 'branch';
    outFile = opts.customOut || path.join(OUT_DIR, `review-${slug}.${ext}`);
    reviewMeta = { branchName, baseRef, mergeBase, commitLog };
    info(`模式=review | 目标=${dirBase} (branch: ${branchName}, base: ${baseRef})`);
  } else if (opts.mode === 'design') {
    targetDir = MAIN_REPO_ROOT;
    promptFile = path.join(PROMPT_DIR, 'design.md');
    let slug = 'repo';

    if (opts.positional.length === 0) {
      fileList = expandPathsInDir(targetDir, ['.'], { includeTests: opts.withTests, skipMeta: true });
      if (!opts.fullFlag && opts.compressFlag !== 'off') repomixExtraArgs.push('--compress');
    } else {
      const candidates = [];
      for (const anchor of ['AGENTS.md', 'go.mod', '.coderabbit.yaml']) {
        if (isFile(path.join(targetDir, anchor))) candidates.push(anchor);
      }
      candidates.push(...opts.positional);
      fileList = expandPathsInDir(targetDir, candidates, { includeTests: opts.withTests, skipMeta: false });
      if (fileList.length === 0) die('指定路径下没有可打包的源码文件。');
      if (opts.compressFlag === 'on') repomixExtraArgs.push('--compress');
      slug = sanitizeName(opts.positional.join('-')) || 'custom';
    }

    if (opts.issueList) slug = `${slug}-issue${sanitizeName(opts.issueList)}`;
    outFile = opts.customOut || path.join(OUT_DIR, `design-${slug}.${ext}`);
    info(`模式=design | 范围=${opts.positional.length > 0 ? opts.positional.join(' ') : '整仓骨架(compress)'}`);
  } else if (opts.mode === 'scope') {
    if (opts.positional.length === 0) die('scope 模式至少需要指定一个文件或目录路径');
    targetDir = process.cwd();
    if (git(targetDir, ['rev-parse', '--is-inside-work-tree'], true).status !== 0) {
      targetDir = MAIN_REPO_ROOT;
    }

    if (opts.scopePrompt === 'review') promptFile = path.join(PROMPT_DIR, 'review.md');
    else if (opts.scopePrompt === 'design') promptFile = path.join(PROMPT_DIR, 'design.md');
    else if (opts.scopePrompt === 'none') promptFile = '';
    else die('--prompt 仅支持 review | design | none');

    const candidates = [];
    if (isFile(path.join(targetDir, 'AGENTS.md'))) candidates.push('AGENTS.md');
    if (isFile(path.join(targetDir, 'go.mod'))) candidates.push('go.mod');
    candidates.push(...opts.positional);

    fileList = expandPathsInDir(targetDir, candidates, { includeTests: true, skipMeta: false });
    if (fileList.length === 0) die('指定路径下没有可打包的文件。');
    if (opts.compressFlag === 'on') repomixExtraArgs.push('--compress');

    const slug = sanitizeName(opts.positional.join('-')) || 'scope';
    outFile = opts.customOut || path.join(OUT_DIR, `scope-${slug}.${ext}`);
    info(`模式=scope | 范围=${opts.positional.join(' ')}`);
  }

  outFile = path.resolve(outFile);
  fs.mkdirSync(path.dirname(outFile), { recursive: true });

  const runner = resolveRepomixInvocation();
  const repomixArgs = [
    ...runner.prefixArgs,
    '--stdin',
    '-c',
    CONFIG_FILE,
    '--style',
    opts.style,
    '-o',
    outFile,
    '--output-show-line-numbers',
  ];
  if (promptFile) repomixArgs.push('--instruction-file-path', promptFile);
  if (opts.noSecurityCheck) repomixArgs.push('--no-security-check');
  repomixArgs.push(...repomixExtraArgs);

  info(
    `正在调用 ${runner.label} 打包 ${fileList.length} 个文件（${
      opts.noSecurityCheck ? '已跳过 Secretlint' : '启用 Secretlint 安全检查'
    }）...`,
  );

  const repomixRes = spawnSync(runner.cmd, repomixArgs, {
    cwd: targetDir,
    input: `${fileList.join('\n')}\n`,
    stdio: ['pipe', 'inherit', 'inherit'],
    shell: runner.shell,
    maxBuffer: MAX_BUFFER,
  });
  if (repomixRes.error) die(`执行 Repomix 失败：${repomixRes.error.message}`);
  if (repomixRes.status !== 0) die(`Repomix 退出码异常（${repomixRes.status}）`);

  const blocked = opts.noSecurityCheck ? [] : findBlockedFiles(fileList, outFile, opts.style);
  const extraSections = [];

  if (opts.mode === 'review' || opts.mode === 'scope' || opts.positional.length > 0) {
    extraSections.push(buildRepoOverviewTree(targetDir, opts.style));
  }

  // Generate git diff AFTER Secretlint check so blocked files are never leaked via diff
  if (opts.mode === 'review' && reviewMeta) {
    const diffExcludes = [...DIFF_EXCLUDE_PATHSPECS, ...blocked.map((b) => `:!${b}`)];
    const committedDiff = git(targetDir, ['diff', reviewMeta.mergeBase, 'HEAD', '--', '.', ...diffExcludes]).stdout.trim();
    const uncommittedDiff = git(targetDir, ['diff', 'HEAD', '--', '.', ...diffExcludes]).stdout.trim();

    if (opts.style === 'xml') {
      const parts = [
        `<git_review_diff branch="${reviewMeta.branchName}" base="${reviewMeta.baseRef}" merge_base="${reviewMeta.mergeBase.slice(0, 12)}">`,
      ];
      if (blocked.length > 0) {
        parts.push(
          `<security_redacted_files>\nThe following files were excluded by Secretlint and omitted from both <files> and diff:\n${blocked
            .map((b) => `- ${b}`)
            .join('\n')}\n</security_redacted_files>`,
        );
      }
      if (reviewMeta.commitLog) parts.push(`<commits>\n${reviewMeta.commitLog}\n</commits>`);
      if (committedDiff) parts.push(`<committed_diff>\n${committedDiff}\n</committed_diff>`);
      if (uncommittedDiff) parts.push(`<uncommitted_diff>\n${uncommittedDiff}\n</uncommitted_diff>`);
      parts.push('</git_review_diff>');
      extraSections.push(parts.join('\n'));
    } else {
      const parts = [
        `# Git Review Diff (\`${reviewMeta.branchName}\` vs \`${reviewMeta.baseRef}\` @ \`${reviewMeta.mergeBase.slice(0, 12)}\`)`,
      ];
      if (blocked.length > 0) {
        parts.push(`> Security Note: Excluded by Secretlint and omitted from diff: ${blocked.join(', ')}`);
      }
      if (reviewMeta.commitLog) parts.push(`## Commits\n\`\`\`text\n${reviewMeta.commitLog}\n\`\`\``);
      if (committedDiff) parts.push(`## Committed Diff\n\`\`\`diff\n${committedDiff}\n\`\`\``);
      if (uncommittedDiff) parts.push(`## Uncommitted Working Tree Diff\n\`\`\`diff\n${uncommittedDiff}\n\`\`\``);
      extraSections.push(parts.join('\n\n'));
    }
  }

  let discoveredRefs = [];
  if (opts.prNum) {
    prRes ??= fetchPrAndReviews(ghRepo, opts.prNum, opts.style, opts.noPrComments);
    extraSections.push(prRes.text);
    discoveredRefs = prRes.discoveredRefs;
    stats.prComments = prRes.prComments;
    stats.prThreads = prRes.prThreads;
  }

  const issuesRes = fetchIssuesAll(ghRepo, opts.issueList, discoveredRefs, {
    allowAuto: !opts.noAutoIssues,
    maxAuto: opts.maxAutoIssues,
    selfPr: opts.prNum ? Number.parseInt(opts.prNum, 10) : -1,
    style: opts.style,
  });
  if (issuesRes.text) extraSections.push(issuesRes.text);
  stats.issuesExplicit = issuesRes.explicit;
  stats.issuesAuto = issuesRes.auto;

  injectExtraSections(outFile, extraSections, opts.style);
  printFinalSummary(outFile, blocked, opts.noSecurityCheck, stats);

  if (tipMsg) console.log(`  💡 ${tipMsg}`);

  if (opts.doCopy) {
    if (copyFileToClipboard(outFile)) {
      console.log('  📋 已将完整内容复制到剪贴板（可直接粘贴到 Gemini 网页端）。');
    } else {
      console.error('  ⚠️ 复制到剪贴板失败，请直接拖拽上方输出文件。');
    }
  }

  if (opts.doOpen) {
    if (revealInFileManager(outFile)) {
      console.log('  📂 已在文件管理器中选中输出文件，可直接拖入 Gemini 网页端。');
    } else {
      console.error('  ⚠️ 无法自动打开文件管理器，请手动打开上方路径。');
    }
  }
}

main();
