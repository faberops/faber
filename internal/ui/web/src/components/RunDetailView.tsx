import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  computeCachePct,
  fetchArtifactText,
  formatBytes,
  formatDuration,
  formatDurationMs,
  formatInt,
  formatTimestamp,
  formatUSD,
  prettyJSON,
} from '../api';
import type { ArtifactMeta, RunDetailResponse, RunStep } from '../types';
import { CopyButton, PhasePill, PRBadge, StepKindBadge, TierBadge } from './Badges';
import { DiffViewer } from './DiffViewer';

type DetailTab = 'timeline' | 'diff' | 'validation' | 'io';

interface LoadedArtifact {
  loading: boolean;
  text?: string;
  contentType?: string;
  error?: string;
}

export function RunDetailView({
  detail,
  loading,
  error,
  onBack,
  onRefresh,
}: {
  detail: RunDetailResponse | null;
  loading: boolean;
  error: string | null;
  onBack: () => void;
  onRefresh: () => void;
}) {
  const [tab, setTab] = useState<DetailTab>('timeline');
  const [expandedSteps, setExpandedSteps] = useState<Record<string, boolean>>({});
  const [artifactsCache, setArtifactsCache] = useState<Record<string, LoadedArtifact>>({});
  const [activeDiffId, setActiveDiffId] = useState<string>('');
  const [activeValidationId, setActiveValidationId] = useState<string>('');
  const [inspectedArtifactId, setInspectedArtifactId] = useState<string>('');

  const diffArtifacts = useMemo(
    () => (detail?.artifacts ?? []).filter((a) => a.kind === 'git_diff'),
    [detail?.artifacts],
  );
  const validationArtifacts = useMemo(
    () => (detail?.artifacts ?? []).filter((a) => a.kind === 'validation_log'),
    [detail?.artifacts],
  );

  const loadArtifact = useCallback(
    async (artifactId: string) => {
      if (!artifactId) return;
      const existing = artifactsCache[artifactId];
      if (existing && (existing.loading || existing.text !== undefined)) {
        return;
      }
      setArtifactsCache((prev) => ({
        ...prev,
        [artifactId]: { loading: true },
      }));
      try {
        const res = await fetchArtifactText(artifactId);
        setArtifactsCache((prev) => ({
          ...prev,
          [artifactId]: { loading: false, text: res.text, contentType: res.contentType },
        }));
      } catch (err) {
        const msg = err instanceof Error ? err.message : 'Failed to fetch artifact';
        setArtifactsCache((prev) => ({
          ...prev,
          [artifactId]: { loading: false, error: msg },
        }));
      }
    },
    [artifactsCache],
  );

  useEffect(() => {
    if (diffArtifacts.length > 0 && !activeDiffId) {
      setActiveDiffId(diffArtifacts[0].id);
    }
  }, [diffArtifacts, activeDiffId]);

  useEffect(() => {
    if (validationArtifacts.length > 0 && !activeValidationId) {
      setActiveValidationId(validationArtifacts[0].id);
    }
  }, [validationArtifacts, activeValidationId]);

  useEffect(() => {
    if (tab === 'diff' && activeDiffId) {
      void loadArtifact(activeDiffId);
    }
  }, [tab, activeDiffId, loadArtifact]);

  useEffect(() => {
    if (tab === 'validation' && activeValidationId) {
      void loadArtifact(activeValidationId);
    }
  }, [tab, activeValidationId, loadArtifact]);

  const toggleStep = (step: RunStep) => {
    setExpandedSteps((prev) => ({
      ...prev,
      [step.id]: !prev[step.id],
    }));
  };

  if (loading && !detail) {
    return <div className="panel empty-state">Loading remediation run</div>;
  }

  if (error && !detail) {
    return (
      <div className="stack-md">
        <button type="button" className="btn btn-ghost btn-xs" onClick={onBack}>
          Back to runs
        </button>
        <div className="panel error-banner">
          <strong>Failed to load run</strong>
          <p>{error}</p>
        </div>
      </div>
    );
  }

  if (!detail) {
    return null;
  }

  const { run, steps, artifacts } = detail;
  const activeDiff = activeDiffId ? artifactsCache[activeDiffId] : undefined;
  const activeValidation = activeValidationId ? artifactsCache[activeValidationId] : undefined;

  return (
    <div className="stack-md">
      <div className="detail-top-bar">
        <button type="button" className="btn btn-ghost btn-xs" onClick={onBack}>
          Back to runs
        </button>
        <button type="button" className="btn btn-ghost btn-xs" onClick={onRefresh}>
          Refresh
        </button>
      </div>

      <section className="panel stack-md">
        <div className="detail-head">
          <div>
            <div className="detail-title-row">
              <h2 className="mono">{run.name}</h2>
              <PhasePill phase={run.phase} />
              <TierBadge tier={run.tier} />
              {run.dryRun && <span className="badge badge-amber">dryRun</span>}
            </div>
            <div className="muted small mono">
              {run.namespace}/{run.name} | policy: {run.policyName} | repo: {run.repoName}
              {run.dedupeKey ? ` | dedupeKey: ${run.dedupeKey}` : ''}
              {run.triggerSource ? ` | trigger: ${run.triggerSource}` : ''}
            </div>
          </div>
          <div className="pr-detail-box">
            <div className="metric-key">Pull request</div>
            <PRBadge
              prNumber={run.prNumber}
              prUrl={run.prUrl}
              prState={run.prState}
              prVerified={run.prVerified}
            />
            {run.prBranch && (
              <div className="muted xs mono">
                {run.prBranch}
                {run.prCommitSha ? ` @ ${run.prCommitSha.slice(0, 8)}` : ''}
              </div>
            )}
          </div>
        </div>

        <div className="summary-strip">
          <div>
            <span className="metric-key">Model</span>
            <span className="metric-val mono">{run.modelPrimary || 'n/a'}</span>
          </div>
          <div>
            <span className="metric-key">Steps</span>
            <span className="metric-val mono">{run.steps}</span>
          </div>
          <div>
            <span className="metric-key">Duration</span>
            <span className="metric-val mono">{formatDuration(run.startedAt, run.finishedAt)}</span>
          </div>
          <div>
            <span className="metric-key">USD spend</span>
            <span className="metric-val mono">{formatUSD(run.costUsd)}</span>
          </div>
          <div>
            <span className="metric-key">Prompt cache</span>
            <span className="metric-val mono">
              {computeCachePct(run.inputTokens, run.cachedTokens)} ({formatInt(run.cachedTokens)}/
              {formatInt(run.inputTokens)})
            </span>
          </div>
          <div>
            <span className="metric-key">Output / Reasoning</span>
            <span className="metric-val mono">
              {formatInt(run.outputTokens)} / {formatInt(run.reasoningTokens)}
            </span>
          </div>
          <div>
            <span className="metric-key">Started</span>
            <span className="metric-val">{formatTimestamp(run.startedAt)}</span>
          </div>
          <div>
            <span className="metric-key">Finished</span>
            <span className="metric-val">{formatTimestamp(run.finishedAt)}</span>
          </div>
        </div>

        {run.error && (
          <div className="error-banner compact">
            <strong>Run error</strong>
            <pre className="code-block compact mono">{run.error}</pre>
          </div>
        )}

        {(run.suggestedRule || run.lesson) && (
          <div className="callout-amber">
            <div className="callout-head">
              <div>
                <strong>Suggested repository rule (human review required)</strong>
                <p className="muted small">
                  Add approved rules to GitOpsRepository spec.context. Faber never mutates prompts
                  silently.
                </p>
              </div>
              {run.suggestedRule && <CopyButton text={run.suggestedRule} label="Copy rule" />}
            </div>
            {run.suggestedRule && (
              <pre className="code-block mono">{run.suggestedRule}</pre>
            )}
            {run.lesson && (
              <div className="lesson-note">
                <span className="metric-key">Recorded lesson</span>
                <p>{run.lesson}</p>
              </div>
            )}
          </div>
        )}
      </section>

      <div className="tabs-bar">
        <button
          type="button"
          className={`tab-btn ${tab === 'timeline' ? 'active' : ''}`}
          onClick={() => setTab('timeline')}
        >
          Step timeline ({steps.length})
        </button>
        <button
          type="button"
          className={`tab-btn ${tab === 'diff' ? 'active' : ''}`}
          onClick={() => setTab('diff')}
        >
          Diff viewer ({diffArtifacts.length})
        </button>
        <button
          type="button"
          className={`tab-btn ${tab === 'validation' ? 'active' : ''}`}
          onClick={() => setTab('validation')}
        >
          Validation logs ({validationArtifacts.length})
        </button>
        <button
          type="button"
          className={`tab-btn ${tab === 'io' ? 'active' : ''}`}
          onClick={() => setTab('io')}
        >
          Input / Output & artifacts ({artifacts.length})
        </button>
      </div>

      {tab === 'timeline' && (
        <section className="panel stack-sm">
          {steps.length === 0 ? (
            <div className="empty-state">No execution steps recorded for this run.</div>
          ) : (
            <div className="timeline">
              {steps.map((step) => {
                const isOpen = !!expandedSteps[step.id];
                const blobState = step.rawBlobId ? artifactsCache[step.rawBlobId] : undefined;
                return (
                  <div key={step.id} className="step-item">
                    <button
                      type="button"
                      className="step-summary"
                      onClick={() => toggleStep(step)}
                    >
                      <span className="step-seq mono">#{step.seq}</span>
                      <StepKindBadge kind={step.kind} />
                      <span className="step-name mono">{step.name || step.model || step.kind}</span>
                      {step.truncated && <span className="badge badge-amber">truncated</span>}
                      {step.rawBlobId && <span className="badge badge-cyan">artifact</span>}
                      <span className="step-meta mono">
                        {step.durationMs ? formatDurationMs(step.durationMs) : ''}
                        {step.inputTokens ? ` | ${formatInt(step.inputTokens)} in` : ''}
                        {step.outputTokens ? ` / ${formatInt(step.outputTokens)} out` : ''}
                        {step.costUsd ? ` | ${formatUSD(step.costUsd)}` : ''}
                      </span>
                      <span className="muted xs">{isOpen ? 'Hide' : 'Inspect'}</span>
                    </button>

                    {isOpen && (
                      <div className="step-body stack-sm">
                        <div className="muted xs mono">
                          Recorded at {formatTimestamp(step.createdAt)}
                          {step.model ? ` | model: ${step.model}` : ''}
                          {step.rawBlobId ? ` | artifact: ${step.rawBlobId}` : ''}
                        </div>

                        {step.payloadJson && (
                          <pre className="code-block mono">{prettyJSON(step.payloadJson)}</pre>
                        )}

                        {step.rawBlobId && (
                          <div className="artifact-loader">
                            <div className="row-actions">
                              <button
                                type="button"
                                className="btn btn-primary btn-xs"
                                onClick={() => void loadArtifact(step.rawBlobId!)}
                                disabled={blobState?.loading}
                              >
                                {blobState?.loading
                                  ? 'Loading raw artifact'
                                  : blobState?.text !== undefined
                                    ? 'Raw artifact loaded'
                                    : 'Load full raw artifact'}
                              </button>
                              <a
                                className="btn btn-ghost btn-xs"
                                href={`/api/v1/artifacts/${encodeURIComponent(step.rawBlobId)}?download=1`}
                              >
                                Download raw
                              </a>
                            </div>
                            {blobState?.error && (
                              <div className="error-banner compact">{blobState.error}</div>
                            )}
                            {blobState?.text !== undefined && (
                              <div className="stack-xs">
                                <div className="row-between">
                                  <span className="muted xs mono">
                                    Full artifact ({blobState.contentType})
                                  </span>
                                  <CopyButton text={blobState.text} label="Copy raw" />
                                </div>
                                <pre className="code-block log-block mono">{blobState.text}</pre>
                              </div>
                            )}
                          </div>
                        )}
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          )}
        </section>
      )}

      {tab === 'diff' && (
        <section className="panel stack-sm">
          {diffArtifacts.length === 0 ? (
            <div className="empty-state">No git_diff artifact was recorded for this run.</div>
          ) : (
            <>
              {diffArtifacts.length > 1 && (
                <div className="chip-row">
                  {diffArtifacts.map((art, i) => (
                    <button
                      type="button"
                      key={art.id}
                      className={`btn btn-xs ${activeDiffId === art.id ? 'btn-primary' : 'btn-ghost'}`}
                      onClick={() => setActiveDiffId(art.id)}
                    >
                      Diff #{i + 1} ({formatBytes(art.sizeBytes)})
                    </button>
                  ))}
                </div>
              )}
              {activeDiff?.loading && <div className="empty-state">Loading unified diff</div>}
              {activeDiff?.error && <div className="error-banner compact">{activeDiff.error}</div>}
              {activeDiff?.text !== undefined && (
                <DiffViewer diffText={activeDiff.text} artifactId={activeDiffId} />
              )}
            </>
          )}
        </section>
      )}

      {tab === 'validation' && (
        <section className="panel stack-sm">
          {validationArtifacts.length === 0 ? (
            <div className="empty-state">No validation_log artifact was recorded for this run.</div>
          ) : (
            <>
              <div className="row-between">
                <div className="chip-row">
                  {validationArtifacts.map((art, i) => (
                    <button
                      type="button"
                      key={art.id}
                      className={`btn btn-xs ${
                        activeValidationId === art.id ? 'btn-primary' : 'btn-ghost'
                      }`}
                      onClick={() => setActiveValidationId(art.id)}
                    >
                      Validation #{i + 1} ({formatBytes(art.sizeBytes)})
                    </button>
                  ))}
                </div>
                <div className="row-actions">
                  {activeValidation?.text && (
                    <CopyButton text={activeValidation.text} label="Copy log" />
                  )}
                  {activeValidationId && (
                    <a
                      className="btn btn-ghost btn-xs"
                      href={`/api/v1/artifacts/${encodeURIComponent(activeValidationId)}?download=1`}
                    >
                      Download log
                    </a>
                  )}
                </div>
              </div>
              {activeValidation?.loading && (
                <div className="empty-state">Loading validation log</div>
              )}
              {activeValidation?.error && (
                <div className="error-banner compact">{activeValidation.error}</div>
              )}
              {activeValidation?.text !== undefined && (
                <ValidationLogViewer logText={activeValidation.text} />
              )}
            </>
          )}
        </section>
      )}

      {tab === 'io' && (
        <div className="stack-md">
          <div className="two-col">
            <section className="panel stack-xs">
              <div className="panel-head">
                <h3>Structured input</h3>
                {run.inputJson && <CopyButton text={prettyJSON(run.inputJson)} />}
              </div>
              {run.inputJson ? (
                <pre className="code-block mono">{prettyJSON(run.inputJson)}</pre>
              ) : (
                <div className="muted small">No structured input JSON recorded.</div>
              )}
            </section>

            <section className="panel stack-xs">
              <div className="panel-head">
                <h3>Structured output</h3>
                {run.outputJson && <CopyButton text={prettyJSON(run.outputJson)} />}
              </div>
              {run.outputJson ? (
                <pre className="code-block mono">{prettyJSON(run.outputJson)}</pre>
              ) : (
                <div className="muted small">No structured output JSON recorded yet.</div>
              )}
            </section>
          </div>

          <section className="panel stack-sm">
            <div className="panel-head">
              <h3>Stored artifacts</h3>
              <span className="muted small">{artifacts.length} zstd-compressed blob(s)</span>
            </div>
            {artifacts.length === 0 ? (
              <div className="empty-state">No artifacts attached to this run.</div>
            ) : (
              <div className="table-wrap">
                <table className="data-table">
                  <thead>
                    <tr>
                      <th>ID</th>
                      <th>Kind</th>
                      <th>Content-Type</th>
                      <th>Size</th>
                      <th>Created</th>
                      <th>Actions</th>
                    </tr>
                  </thead>
                  <tbody>
                    {artifacts.map((art: ArtifactMeta) => (
                      <tr key={art.id}>
                        <td className="mono">{art.id}</td>
                        <td>
                          <span className="badge badge-cyan mono">{art.kind}</span>
                        </td>
                        <td className="mono">{art.contentType}</td>
                        <td className="mono">{formatBytes(art.sizeBytes)}</td>
                        <td className="muted">{formatTimestamp(art.createdAt)}</td>
                        <td>
                          <div className="row-actions">
                            <button
                              type="button"
                              className="btn btn-ghost btn-xs"
                              onClick={() => {
                                setInspectedArtifactId(art.id);
                                void loadArtifact(art.id);
                              }}
                            >
                              Preview
                            </button>
                            <a
                              className="btn btn-ghost btn-xs"
                              href={`/api/v1/artifacts/${encodeURIComponent(art.id)}?download=1`}
                            >
                              Download
                            </a>
                          </div>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}

            {inspectedArtifactId && artifactsCache[inspectedArtifactId] && (
              <div className="stack-xs">
                <div className="row-between">
                  <span className="mono small">Artifact {inspectedArtifactId}</span>
                  {artifactsCache[inspectedArtifactId].text && (
                    <CopyButton text={artifactsCache[inspectedArtifactId].text!} />
                  )}
                </div>
                {artifactsCache[inspectedArtifactId].loading && (
                  <div className="muted small">Decompressing artifact</div>
                )}
                {artifactsCache[inspectedArtifactId].error && (
                  <div className="error-banner compact">
                    {artifactsCache[inspectedArtifactId].error}
                  </div>
                )}
                {artifactsCache[inspectedArtifactId].text !== undefined && (
                  <pre className="code-block log-block mono">
                    {artifactsCache[inspectedArtifactId].text}
                  </pre>
                )}
              </div>
            )}
          </section>
        </div>
      )}
    </div>
  );
}

function ValidationLogViewer({ logText }: { logText: string }) {
  const lines = logText.replace(/\r\n/g, '\n').split('\n');
  return (
    <div className="log-shell mono">
      {lines.map((line, idx) => {
        const lower = line.toLowerCase();
        let cls = 'log-line';
        if (lower.includes('error') || lower.includes('failed') || lower.includes('exit code')) {
          cls += ' log-line-err';
        } else if (lower.includes('passed') || lower.includes('valid') || lower.startsWith('$ ')) {
          cls += ' log-line-ok';
        }
        return (
          <div key={idx} className={cls}>
            <span className="log-ln">{idx + 1}</span>
            <span className="log-text">{line || ' '}</span>
          </div>
        );
      })}
    </div>
  );
}
