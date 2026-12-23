import fs from 'node:fs';
import { resolveOrBuildBinary } from './env.js';

export default async function globalSetup(): Promise<() => void> {
  const { binPath, tempDir } = resolveOrBuildBinary();
  process.env.ERI_EVAL_BIN = binPath;
  return () => {
    if (tempDir) fs.rmSync(tempDir, { recursive: true, force: true });
  };
}
