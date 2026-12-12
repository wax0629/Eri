export function PanelEmpty({ children }: { children: string }) {
  return (
    <div
      className="flex h-full flex-1 items-center justify-center px-6 text-center text-[12.5px]"
      style={{ color: 'var(--text-muted)' }}
    >
      {children}
    </div>
  );
}

export function PanelSkeleton({ inline = false }: { inline?: boolean }) {
  return (
    <div
      role="status"
      aria-label="正在加载视图"
      className={inline ? 'h-28 space-y-3 rounded-lg p-3' : 'h-full space-y-3 p-4'}
      style={{ backgroundColor: inline ? 'var(--bg-code)' : 'var(--bg-panel)' }}
    >
      {['38%', '72%', '56%'].map((width) => (
        <div key={width} className="h-2 rounded" style={{ width, backgroundColor: 'var(--bg-subtle)' }} />
      ))}
    </div>
  );
}
