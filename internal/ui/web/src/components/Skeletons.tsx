export function OverviewSkeleton() {
  return (
    <div className="stack-lg" aria-busy="true" aria-label="Loading fleet overview">
      <div className="kpi-grid">
        {Array.from({ length: 6 }).map((_, idx) => (
          <div key={idx} className="kpi-card">
            <div className="skeleton skeleton-label" />
            <div className="skeleton skeleton-kpi" />
            <div className="skeleton skeleton-sub" />
          </div>
        ))}
      </div>
      <div className="policy-health-grid">
        {Array.from({ length: 3 }).map((_, idx) => (
          <div key={idx} className="panel stack-sm">
            <div className="skeleton skeleton-title" />
            <div className="skeleton skeleton-line" />
            <div className="skeleton skeleton-line short" />
          </div>
        ))}
      </div>
      <div className="panel stack-sm">
        <div className="skeleton skeleton-title" />
        {Array.from({ length: 4 }).map((_, idx) => (
          <div key={idx} className="skeleton skeleton-row" />
        ))}
      </div>
    </div>
  );
}

export function RunsTableSkeleton() {
  return (
    <div className="panel stack-sm" aria-busy="true" aria-label="Loading runs">
      {Array.from({ length: 6 }).map((_, idx) => (
        <div key={idx} className="skeleton skeleton-row" />
      ))}
    </div>
  );
}

export function RunDetailSkeleton() {
  return (
    <div className="stack-md" aria-busy="true" aria-label="Loading run detail">
      <div className="panel stack-md">
        <div className="skeleton skeleton-title" />
        <div className="skeleton skeleton-line" />
        <div className="summary-strip">
          {Array.from({ length: 6 }).map((_, idx) => (
            <div key={idx} className="stack-xs">
              <div className="skeleton skeleton-label" />
              <div className="skeleton skeleton-line short" />
            </div>
          ))}
        </div>
      </div>
      <div className="panel stack-sm">
        {Array.from({ length: 4 }).map((_, idx) => (
          <div key={idx} className="skeleton skeleton-row" />
        ))}
      </div>
    </div>
  );
}

export function PoliciesSkeleton() {
  return (
    <div className="stack-md" aria-busy="true" aria-label="Loading policies">
      {Array.from({ length: 2 }).map((_, idx) => (
        <div key={idx} className="panel stack-md">
          <div className="skeleton skeleton-title" />
          <div className="spec-grid">
            <div className="skeleton skeleton-box" />
            <div className="skeleton skeleton-box" />
          </div>
        </div>
      ))}
    </div>
  );
}
