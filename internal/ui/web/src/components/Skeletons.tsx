export function OverviewSkeleton() {
  return (
    <div className="page-stack" role="status" aria-busy="true" aria-label="Loading overview">
      <div className="page-head">
        <div className="stack-xs">
          <div className="skeleton skeleton-title" />
          <div className="skeleton skeleton-sub" />
        </div>
      </div>
      <div className="metric-strip">
        {Array.from({ length: 4 }).map((_, idx) => (
          <div key={idx} className="metric-cell">
            <div className="skeleton skeleton-label" />
            <div className="skeleton skeleton-kpi" />
            <div className="skeleton skeleton-sub" />
          </div>
        ))}
      </div>
      <div className="surface-panel">
        <div className="skeleton skeleton-heading" />
        {Array.from({ length: 5 }).map((_, idx) => (
          <div key={idx} className="skeleton skeleton-row" />
        ))}
      </div>
    </div>
  );
}

export function RunsTableSkeleton() {
  return (
    <div className="surface-panel" role="status" aria-busy="true" aria-label="Loading runs">
      {Array.from({ length: 6 }).map((_, idx) => (
        <div key={idx} className="skeleton skeleton-row" />
      ))}
    </div>
  );
}

export function RunDetailSkeleton() {
  return (
    <div className="page-stack" role="status" aria-busy="true" aria-label="Loading run detail">
      <div className="surface-panel stack-md">
        <div className="skeleton skeleton-title" />
        <div className="skeleton skeleton-sub" />
        <div className="summary-strip">
          {Array.from({ length: 5 }).map((_, idx) => (
            <div key={idx} className="summary-cell">
              <div className="skeleton skeleton-label" />
              <div className="skeleton skeleton-line" />
            </div>
          ))}
        </div>
      </div>
      <div className="detail-split">
        <div className="surface-panel stack-sm">
          {Array.from({ length: 4 }).map((_, idx) => (
            <div key={idx} className="skeleton skeleton-row" />
          ))}
        </div>
        <div className="surface-panel stack-sm">
          <div className="skeleton skeleton-box" />
        </div>
      </div>
    </div>
  );
}

export function PoliciesSkeleton() {
  return (
    <div className="page-stack" role="status" aria-busy="true" aria-label="Loading resources">
      {Array.from({ length: 2 }).map((_, idx) => (
        <div key={idx} className="surface-panel stack-md">
          <div className="skeleton skeleton-title" />
          <div className="skeleton skeleton-row" />
          <div className="skeleton skeleton-row" />
          <div className="skeleton skeleton-row" />
        </div>
      ))}
    </div>
  );
}
