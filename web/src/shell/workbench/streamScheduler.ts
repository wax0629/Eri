export class StreamFrameScheduler {
  private frameId: number | null = null;
  private pending = false;
  private token = 0;

  constructor(private readonly onFlush: () => void) {}

  schedule(): void {
    if (typeof globalThis.requestAnimationFrame !== 'function') {
      this.flushNow();
      return;
    }
    this.pending = true;
    if (this.frameId !== null) {
      return;
    }
    const token = ++this.token;
    const id = globalThis.requestAnimationFrame(() => {
      if (token !== this.token) {
        return;
      }
      this.frameId = null;
      if (!this.pending) {
        return;
      }
      this.pending = false;
      this.onFlush();
    });
    if (token === this.token && this.pending) {
      this.frameId = id;
    }
  }

  cancel(): void {
    this.token += 1;
    if (this.frameId !== null) {
      if (typeof globalThis.cancelAnimationFrame === 'function') {
        globalThis.cancelAnimationFrame(this.frameId);
      }
      this.frameId = null;
    }
    this.pending = false;
  }

  flushIfPending(): void {
    if (!this.pending && this.frameId === null) {
      return;
    }
    this.flushNow();
  }

  flushNow(): void {
    this.cancel();
    this.onFlush();
  }
}
