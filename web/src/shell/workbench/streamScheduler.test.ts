import { afterEach, describe, expect, it, vi } from 'vitest';
import { StreamFrameScheduler } from './streamScheduler';

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('StreamFrameScheduler', () => {
  it('coalesces multiple schedules in the same animation frame into one flush', () => {
    const callbacks: Array<() => void> = [];
    const cancelSpy = vi.fn();
    vi.stubGlobal('requestAnimationFrame', (cb: () => void) => {
      callbacks.push(cb);
      return callbacks.length;
    });
    vi.stubGlobal('cancelAnimationFrame', cancelSpy);

    const onFlush = vi.fn();
    const scheduler = new StreamFrameScheduler(onFlush);

    scheduler.schedule();
    scheduler.schedule();
    scheduler.schedule();

    expect(callbacks).toHaveLength(1);
    expect(onFlush).not.toHaveBeenCalled();

    callbacks[0]();
    expect(onFlush).toHaveBeenCalledTimes(1);
  });

  it('ignores stale rAF callbacks after cancel or flushIfPending', () => {
    const callbacks: Array<() => void> = [];
    const cancelSpy = vi.fn();
    vi.stubGlobal('requestAnimationFrame', (cb: () => void) => {
      callbacks.push(cb);
      return callbacks.length;
    });
    vi.stubGlobal('cancelAnimationFrame', cancelSpy);

    const onFlush = vi.fn();
    const scheduler = new StreamFrameScheduler(onFlush);

    scheduler.schedule();
    scheduler.flushIfPending();
    expect(onFlush).toHaveBeenCalledTimes(1);
    expect(cancelSpy).toHaveBeenCalledWith(1);

    callbacks[0]();
    expect(onFlush).toHaveBeenCalledTimes(1);

    scheduler.schedule();
    scheduler.cancel();
    callbacks[1]();
    expect(onFlush).toHaveBeenCalledTimes(1);
  });

  it('flushes synchronously when requestAnimationFrame is unavailable', () => {
    vi.stubGlobal('requestAnimationFrame', undefined);
    const onFlush = vi.fn();
    const scheduler = new StreamFrameScheduler(onFlush);

    scheduler.schedule();
    expect(onFlush).toHaveBeenCalledTimes(1);
  });
});
