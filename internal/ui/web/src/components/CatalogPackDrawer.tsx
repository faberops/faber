import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  copyToClipboard,
  downloadTextFile,
  fetchCatalogPack,
  isAbortError,
  renderCatalogPack,
} from '../api';
import { useDialogA11y } from '../hooks/useDialogA11y';
import type {
  CatalogCategory,
  CatalogPackDetailResponse,
  CatalogRenderResponse,
  PackParameter,
  RBACRule,
} from '../types';
import {
  CatalogCategoryBadge,
  CatalogTierBadge,
  CopyButton,
  catalogCategoryLabel,
} from './Badges';
import { IconCheck, IconClose, IconCopy, IconDownload, IconRefresh, IconShield } from './Icons';

export interface SelectedCatalogPack {
  category: CatalogCategory;
  name: string;
  source?: string;
}

interface ReadmeBlock {
  kind: 'heading' | 'paragraph' | 'list' | 'code';
  text?: string;
  items?: string[];
}

function parseReadmeBlocks(raw: string): ReadmeBlock[] {
  const lines = raw.replace(/\r\n/g, '\n').split('\n');
  const blocks: ReadmeBlock[] = [];
  let inCode = false;
  let codeLines: string[] = [];
  let listItems: string[] = [];
  let paraLines: string[] = [];

  const flushPara = () => {
    if (paraLines.length > 0) {
      blocks.push({ kind: 'paragraph', text: paraLines.join(' ').trim() });
      paraLines = [];
    }
  };
  const flushList = () => {
    if (listItems.length > 0) {
      blocks.push({ kind: 'list', items: listItems });
      listItems = [];
    }
  };

  for (const line of lines) {
    const trimmed = line.trim();
    if (trimmed.startsWith('```')) {
      flushPara();
      flushList();
      if (inCode) {
        blocks.push({ kind: 'code', text: codeLines.join('\n') });
        codeLines = [];
        inCode = false;
      } else {
        inCode = true;
      }
      continue;
    }
    if (inCode) {
      codeLines.push(line);
      continue;
    }
    if (!trimmed) {
      flushPara();
      flushList();
      continue;
    }
    if (/^#{1,4}\s+/.test(trimmed)) {
      flushPara();
      flushList();
      blocks.push({ kind: 'heading', text: trimmed.replace(/^#{1,4}\s+/, '') });
      continue;
    }
    if (/^[-*]\s+/.test(trimmed)) {
      flushPara();
      listItems.push(trimmed.replace(/^[-*]\s+/, ''));
      continue;
    }
    flushList();
    paraLines.push(trimmed);
  }

  if (inCode && codeLines.length > 0) {
    blocks.push({ kind: 'code', text: codeLines.join('\n') });
  }
  flushPara();
  flushList();
  return blocks;
}

function formatRuleGroups(groups: string[]): string {
  if (!groups || groups.length === 0) return 'core';
  return groups.map((g) => (g === '' ? 'core' : g)).join(', ');
}

function shortDigest(digest?: string): string {
  if (!digest) return '';
  const trimmed = digest.trim();
  if (trimmed.length <= 19) return trimmed;
  return trimmed.slice(0, 19);
}

function buildInitialParamValues(
  detail: CatalogPackDetailResponse,
  defaultNamespace?: string,
): { namespace: string; params: Record<string, string> } {
  const params: Record<string, string> = {};
  let ns = defaultNamespace?.trim() || 'faber';
  for (const p of detail.parameters) {
    const fallback = p.default || (p.enum && p.enum.length > 0 ? p.enum[0] : '');
    if (p.name === 'namespace') {
      ns = defaultNamespace?.trim() || fallback || 'faber';
      params[p.name] = ns;
    } else {
      params[p.name] = fallback;
    }
  }
  return { namespace: ns, params };
}

function splitProvenanceYAML(yaml: string): { headerLines: string[]; body: string } {
  const lines = yaml.split('\n');
  const headerLines: string[] = [];
  let idx = 0;
  while (
    idx < lines.length &&
    (lines[idx].startsWith('# faber-catalog:') || lines[idx].startsWith('# faber-catalog-params:'))
  ) {
    headerLines.push(lines[idx]);
    idx += 1;
  }
  return {
    headerLines,
    body: lines.slice(idx).join('\n'),
  };
}

function RBACRulesList({
  rules,
  tone,
  emptyLabel,
}: {
  rules?: RBACRule[];
  tone: 'read' | 'write';
  emptyLabel: string;
}) {
  if (!rules || rules.length === 0) {
    return <p className="meta">{emptyLabel}</p>;
  }
  return (
    <ul className="catalog-rbac-list">
      {rules.map((rule, idx) => (
        <li
          key={`${tone}-${idx}-${rule.resources.join(',')}`}
          className={`catalog-rbac-rule catalog-rbac-rule-${tone}`}
        >
          <div className="row row-tight">
            <span className="mono label-xs-strong">{rule.resources.join(', ')}</span>
            <span className="meta mono">({formatRuleGroups(rule.apiGroups)})</span>
          </div>
          <div className="row row-tight">
            {rule.verbs.map((verb) => (
              <span
                key={verb}
                className={`subtle-tag mono ${tone === 'write' ? 'catalog-verb-write' : ''}`}
              >
                {verb}
              </span>
            ))}
          </div>
        </li>
      ))}
    </ul>
  );
}

export function CatalogPackDrawer({
  selected,
  defaultNamespace,
  onClose,
  onSelectPack,
  onCopied,
}: {
  selected: SelectedCatalogPack | null;
  defaultNamespace?: string;
  onClose: () => void;
  onSelectPack?: (pack: SelectedCatalogPack) => void;
  onCopied: (label: string) => void;
}) {
  const open = selected !== null;
  const [detail, setDetail] = useState<CatalogPackDetailResponse | null>(null);
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);

  const [namespaceValue, setNamespaceValue] = useState(defaultNamespace?.trim() || 'faber');
  const [paramValues, setParamValues] = useState<Record<string, string>>({});
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});

  const [renderResult, setRenderResult] = useState<CatalogRenderResponse | null>(null);
  const [rendering, setRendering] = useState(false);
  const [renderError, setRenderError] = useState<string | null>(null);
  const [copiedYaml, setCopiedYaml] = useState(false);

  const dialogRef = useRef<HTMLDivElement | null>(null);
  const closeBtnRef = useRef<HTMLButtonElement | null>(null);
  const loadSeqRef = useRef(0);
  const loadAbortRef = useRef<AbortController | null>(null);
  const renderSeqRef = useRef(0);
  const renderAbortRef = useRef<AbortController | null>(null);
  const copiedTimerRef = useRef<number | null>(null);

  useDialogA11y({
    open,
    dialogRef,
    initialFocusRef: closeBtnRef,
    onClose,
  });

  useEffect(() => {
    return () => {
      loadAbortRef.current?.abort();
      renderAbortRef.current?.abort();
      if (copiedTimerRef.current !== null) {
        window.clearTimeout(copiedTimerRef.current);
      }
    };
  }, []);

  const executeRender = useCallback(
    async (
      pack: CatalogPackDetailResponse,
      ns: string,
      values: Record<string, string>,
    ) => {
      renderAbortRef.current?.abort();
      const controller = new AbortController();
      renderAbortRef.current = controller;
      const seq = ++renderSeqRef.current;

      setRendering(true);
      setRenderError(null);
      try {
        const cleanParams: Record<string, string> = {};
        for (const p of pack.parameters) {
          const val = p.name === 'namespace' ? ns.trim() : (values[p.name] ?? '').trim();
          if (val !== '') {
            cleanParams[p.name] = val;
          }
        }
        const res = await renderCatalogPack(
          {
            category: pack.category,
            name: pack.name,
            source: pack.source || undefined,
            namespace: ns.trim() || undefined,
            params: cleanParams,
          },
          controller.signal,
        );
        if (seq !== renderSeqRef.current || controller.signal.aborted) return;
        setRenderResult(res);
      } catch (err) {
        if (seq !== renderSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
        setRenderError(err instanceof Error ? err.message : 'Failed to render catalog pack');
      } finally {
        if (seq === renderSeqRef.current) {
          setRendering(false);
        }
      }
    },
    [],
  );

  const loadPackDetail = useCallback(
    async (target: SelectedCatalogPack) => {
      loadAbortRef.current?.abort();
      renderAbortRef.current?.abort();
      const controller = new AbortController();
      loadAbortRef.current = controller;
      const seq = ++loadSeqRef.current;

      setLoading(true);
      setLoadError(null);
      setDetail(null);
      setRenderResult(null);
      setRenderError(null);
      setFieldErrors({});

      try {
        const res = await fetchCatalogPack(
          target.category,
          target.name,
          target.source,
          controller.signal,
        );
        if (seq !== loadSeqRef.current || controller.signal.aborted) return;
        setDetail(res);
        const init = buildInitialParamValues(res, defaultNamespace);
        setNamespaceValue(init.namespace);
        setParamValues(init.params);

        const missingRequired = res.parameters.some((p) => {
          if (!p.required) return false;
          const v = p.name === 'namespace' ? init.namespace : init.params[p.name];
          return !v || v.trim() === '';
        });
        if (!missingRequired) {
          void executeRender(res, init.namespace, init.params);
        }
      } catch (err) {
        if (seq !== loadSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
        setLoadError(err instanceof Error ? err.message : 'Failed to load catalog pack');
      } finally {
        if (seq === loadSeqRef.current) {
          setLoading(false);
        }
      }
    },
    [defaultNamespace, executeRender],
  );

  useEffect(() => {
    if (!selected) {
      loadAbortRef.current?.abort();
      renderAbortRef.current?.abort();
      return;
    }
    void loadPackDetail(selected);
  }, [selected, loadPackDetail]);

  const hasNamespaceParam = useMemo(
    () => Boolean(detail?.parameters.some((p) => p.name === 'namespace')),
    [detail],
  );
  const namespaceParamMeta = useMemo<PackParameter | undefined>(
    () => detail?.parameters.find((p) => p.name === 'namespace'),
    [detail],
  );
  const otherParams = useMemo<PackParameter[]>(
    () => (detail?.parameters ?? []).filter((p) => p.name !== 'namespace'),
    [detail],
  );

  const readmeBlocks = useMemo(
    () => (detail?.readmeMd ? parseReadmeBlocks(detail.readmeMd) : []),
    [detail?.readmeMd],
  );

  const dependenciesList = useMemo(() => {
    if (!detail?.dependsOn) return [];
    const items: Array<{ category: CatalogCategory; name: string; version?: string }> = [];
    const groups: Array<[CatalogCategory, typeof detail.dependsOn.inputs]> = [
      ['inputs', detail.dependsOn.inputs],
      ['tools', detail.dependsOn.tools],
      ['outputs', detail.dependsOn.outputs],
      ['recipes', detail.dependsOn.recipes],
    ];
    for (const [cat, list] of groups) {
      for (const dep of list ?? []) {
        items.push({ category: cat, name: dep.name, version: dep.version });
      }
    }
    return items;
  }, [detail?.dependsOn]);

  if (!open || !selected) return null;

  const activeRBAC = renderResult?.rbacDelta ?? detail?.rbacDelta;
  const activeSecrets = renderResult?.requiredSecrets ?? detail?.requiredSecrets ?? [];
  const readRules = activeRBAC?.read ?? [];
  const writeRules = activeRBAC?.write ?? [];

  const handleSubmitRender = (e: FormEvent) => {
    e.preventDefault();
    if (!detail) return;
    const errors: Record<string, string> = {};
    for (const p of detail.parameters) {
      const val = p.name === 'namespace' ? namespaceValue.trim() : (paramValues[p.name] ?? '').trim();
      if (p.required && !val) {
        errors[p.name] = `${p.name} is required`;
      } else if (p.enum && p.enum.length > 0 && val && !p.enum.includes(val)) {
        errors[p.name] = `Must be one of ${p.enum.join(', ')}`;
      }
    }
    setFieldErrors(errors);
    if (Object.keys(errors).length > 0) return;
    void executeRender(detail, namespaceValue, paramValues);
  };

  const handleResetDefaults = () => {
    if (!detail) return;
    const init = buildInitialParamValues(detail, defaultNamespace);
    setNamespaceValue(init.namespace);
    setParamValues(init.params);
    setFieldErrors({});
    setRenderError(null);
  };

  const handleCopyYaml = async () => {
    if (!renderResult?.yaml) return;
    const ok = await copyToClipboard(renderResult.yaml);
    if (ok) {
      setCopiedYaml(true);
      onCopied(`${renderResult.packId} GitOps YAML`);
      if (copiedTimerRef.current !== null) {
        window.clearTimeout(copiedTimerRef.current);
      }
      copiedTimerRef.current = window.setTimeout(() => {
        setCopiedYaml(false);
        copiedTimerRef.current = null;
      }, 1800);
    }
  };

  const handleDownloadYaml = () => {
    if (!renderResult?.yaml) return;
    const safeName = `${renderResult.category}-${renderResult.name}.yaml`.replace(/[^a-zA-Z0-9._-]/g, '-');
    downloadTextFile(safeName, renderResult.yaml);
    onCopied(`Downloaded ${safeName}`);
  };

  const splitYaml = renderResult ? splitProvenanceYAML(renderResult.yaml) : null;
  const isRW = detail?.tier === 'rw';
  const effectiveTrust = detail?.defaultTrustMode || (isRW ? 'HITL' : 'Observe');

  return (
    <div className="modal-backdrop catalog-drawer-backdrop" role="presentation" onClick={onClose}>
      <div
        ref={dialogRef}
        className="modal-dialog catalog-drawer"
        role="dialog"
        aria-modal="true"
        aria-labelledby="catalog-drawer-title"
        tabIndex={-1}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <div className="stack-xs min-w-0">
            <div className="row row-snug">
              <h2 id="catalog-drawer-title" className="truncate">
                {detail?.title ?? `${selected.category}/${selected.name}`}
              </h2>
              {detail?.version && <span className="subtle-tag mono">v{detail.version}</span>}
            </div>
            <div className="meta meta-pairs mono">
              <span>{detail?.id ?? `${selected.category}/${selected.name}`}</span>
              {detail?.source && <span>source {detail.source}</span>}
              {detail?.digest && (
                <span title={detail.digest}>{shortDigest(detail.digest)}</span>
              )}
            </div>
            {detail && (
              <div className="row row-snug">
                <CatalogCategoryBadge category={detail.category} />
                <CatalogTierBadge tier={detail.tier} defaultTrustMode={detail.defaultTrustMode} />
              </div>
            )}
          </div>
          <button
            ref={closeBtnRef}
            type="button"
            className="modal-close"
            onClick={onClose}
            aria-label="Close pack details"
          >
            <IconClose size={16} className="icon" />
          </button>
        </div>

        <div className="modal-body stack-lg">
          {loading && (
            <div className="stack-sm" role="status" aria-live="polite">
              <p className="meta">Loading pack metadata and RBAC delta</p>
              <div className="skel skel-block" />
              <div className="skel skel-block" />
            </div>
          )}

          {loadError && (
            <div className="callout callout-error" role="alert">
              <div className="spread">
                <span className="body-sm">{loadError}</span>
                <button
                  type="button"
                  className="btn quiet sm"
                  onClick={() => void loadPackDetail(selected)}
                >
                  Retry
                </button>
              </div>
            </div>
          )}

          {detail && (
            <>
              {isRW && (
                <div className="callout callout-warn" role="status">
                  <div className="stack-xs">
                    <span className="label-xs-strong">
                      Live cluster mutation pack defaults to {effectiveTrust}
                    </span>
                    <span className="meta">
                      Read-write packs start in {effectiveTrust} mode so every live action requires explicit review before execution. Review the Write RBAC delta below before deploying.
                    </span>
                  </div>
                </div>
              )}

              <section className="stack-sm" aria-label="Pack overview">
                <p className="body-sm">{detail.description}</p>
                <div className="row row-snug">
                  {detail.minFaberVersion && (
                    <span className="subtle-tag mono">Faber &gt;= {detail.minFaberVersion}</span>
                  )}
                  {(detail.tags ?? []).map((tag) => (
                    <span key={tag} className="subtle-tag mono">
                      #{tag}
                    </span>
                  ))}
                </div>
                {detail.sourceRef && (
                  <div className="meta mono catalog-break-all">ref {detail.sourceRef}</div>
                )}
                {detail.maintainers && detail.maintainers.length > 0 && (
                  <div className="meta">Maintainers: {detail.maintainers.join(', ')}</div>
                )}
                {dependenciesList.length > 0 && (
                  <div className="stack-xs">
                    <span className="eyebrow">Pack dependencies</span>
                    <div className="row row-tight">
                      {dependenciesList.map((dep) => {
                        const depKey = `${dep.category}/${dep.name}`;
                        return onSelectPack ? (
                          <button
                            key={depKey}
                            type="button"
                            className="btn quiet sm mono"
                            onClick={() =>
                              onSelectPack({
                                category: dep.category,
                                name: dep.name,
                                source: detail.source,
                              })
                            }
                          >
                            {catalogCategoryLabel(dep.category)}: {dep.name}
                            {dep.version ? ` (${dep.version})` : ''}
                          </button>
                        ) : (
                          <span key={depKey} className="subtle-tag mono">
                            {depKey}
                            {dep.version ? ` ${dep.version}` : ''}
                          </span>
                        );
                      })}
                    </div>
                  </div>
                )}
              </section>

              {readmeBlocks.length > 0 && (
                <details className="quiet-disclosure" open={readmeBlocks.length <= 6}>
                  <summary>README summary</summary>
                  <div className="catalog-readme stack-sm">
                    {readmeBlocks.map((block, idx) => {
                      if (block.kind === 'heading') {
                        return (
                          <h4 key={idx} className="catalog-readme-heading">
                            {block.text}
                          </h4>
                        );
                      }
                      if (block.kind === 'list' && block.items) {
                        return (
                          <ul key={idx} className="catalog-readme-list">
                            {block.items.map((item, i) => (
                              <li key={i} className="body-sm">
                                {item}
                              </li>
                            ))}
                          </ul>
                        );
                      }
                      if (block.kind === 'code') {
                        return (
                          <pre key={idx} className="code-block">
                            {block.text}
                          </pre>
                        );
                      }
                      return (
                        <p key={idx} className="body-sm">
                          {block.text}
                        </p>
                      );
                    })}
                  </div>
                </details>
              )}

              <section className="stack-sm catalog-section" aria-label="Secrets and RBAC delta">
                <div className="spread">
                  <div className="row row-tight">
                    <IconShield size={14} className="icon-sm" />
                    <h3>Secrets and RBAC delta</h3>
                  </div>
                  <div className="row row-tight">
                    <span className="subtle-tag mono tabular-nums">
                      Read RBAC: {readRules.length}
                    </span>
                    <span
                      className={`subtle-tag mono tabular-nums ${
                        writeRules.length > 0 ? 'catalog-verb-write' : ''
                      }`}
                    >
                      Write RBAC: {writeRules.length}
                    </span>
                  </div>
                </div>

                <div className="stack-xs">
                  <span className="eyebrow">Required secrets</span>
                  {activeSecrets.length > 0 ? (
                    <div className="row row-tight">
                      {activeSecrets.map((secret) => (
                        <span key={secret} className="subtle-tag mono catalog-secret-tag">
                          {secret}
                        </span>
                      ))}
                    </div>
                  ) : (
                    <p className="meta">No additional Kubernetes Secrets required by this pack.</p>
                  )}
                </div>

                <div className="catalog-rbac-grid">
                  <div className="catalog-rbac-card stack-xs">
                    <div className="spread">
                      <span className="eyebrow">Read RBAC rules</span>
                      <span className="meta mono tabular-nums">{readRules.length}</span>
                    </div>
                    <RBACRulesList
                      rules={readRules}
                      tone="read"
                      emptyLabel="No extra read ClusterRole rules declared."
                    />
                  </div>
                  <div className="catalog-rbac-card stack-xs">
                    <div className="spread">
                      <span className="eyebrow">Write RBAC rules</span>
                      <span className="meta mono tabular-nums">{writeRules.length}</span>
                    </div>
                    <RBACRulesList
                      rules={writeRules}
                      tone="write"
                      emptyLabel="Zero live cluster write permissions required."
                    />
                  </div>
                </div>

                <div className="stack-xs">
                  <div className="spread">
                    <span className="eyebrow">Helm values RBAC snippet</span>
                    {activeRBAC?.helmRbacValues && (
                      <CopyButton
                        text={activeRBAC.helmRbacValues}
                        label="Copy Helm RBAC"
                        onCopied={onCopied}
                      />
                    )}
                  </div>
                  {activeRBAC?.helmRbacValues ? (
                    <pre className="code-block">{activeRBAC.helmRbacValues}</pre>
                  ) : (
                    <p className="meta">
                      No extra Helm chart RBAC values needed beyond the default installation.
                    </p>
                  )}
                </div>
              </section>

              <section className="stack-sm catalog-section" aria-label="Render parameters">
                <div className="spread">
                  <div className="stack-xs">
                    <h3>Configure and render</h3>
                    <p className="meta">
                      Render provenance-pinned GitOps YAML with your cluster parameters. Works in read-only UI mode.
                    </p>
                  </div>
                  <button
                    type="button"
                    className="btn quiet sm"
                    onClick={handleResetDefaults}
                    disabled={rendering}
                  >
                    Reset defaults
                  </button>
                </div>

                <form className="stack-md" onSubmit={handleSubmitRender} noValidate>
                  <div className="catalog-param-grid">
                    <div className="form-field">
                      <label className="form-label" htmlFor="catalog-param-namespace">
                        <span className="mono">namespace</span>
                        {namespaceParamMeta?.required && (
                          <span className="catalog-required-badge">Required</span>
                        )}
                      </label>
                      {namespaceParamMeta?.enum && namespaceParamMeta.enum.length > 0 ? (
                        <select
                          id="catalog-param-namespace"
                          value={namespaceValue}
                          aria-invalid={Boolean(fieldErrors.namespace)}
                          aria-describedby={
                            fieldErrors.namespace
                              ? 'catalog-param-namespace-err'
                              : namespaceParamMeta.description
                                ? 'catalog-param-namespace-desc'
                                : undefined
                          }
                          className={fieldErrors.namespace ? 'input-invalid' : undefined}
                          onChange={(e) => {
                            const val = e.target.value;
                            setNamespaceValue(val);
                            if (hasNamespaceParam) {
                              setParamValues((prev) => ({ ...prev, namespace: val }));
                            }
                            setFieldErrors((prev) => {
                              if (!prev.namespace) return prev;
                              const next = { ...prev };
                              delete next.namespace;
                              return next;
                            });
                          }}
                        >
                          {namespaceParamMeta.enum.map((opt) => (
                            <option key={opt} value={opt}>
                              {opt}
                            </option>
                          ))}
                        </select>
                      ) : (
                        <input
                          id="catalog-param-namespace"
                          type="text"
                          value={namespaceValue}
                          placeholder={namespaceParamMeta?.default || 'faber'}
                          aria-invalid={Boolean(fieldErrors.namespace)}
                          aria-describedby={
                            fieldErrors.namespace
                              ? 'catalog-param-namespace-err'
                              : 'catalog-param-namespace-desc'
                          }
                          className={fieldErrors.namespace ? 'input-invalid' : undefined}
                          onChange={(e) => {
                            const val = e.target.value;
                            setNamespaceValue(val);
                            if (hasNamespaceParam) {
                              setParamValues((prev) => ({ ...prev, namespace: val }));
                            }
                            setFieldErrors((prev) => {
                              if (!prev.namespace) return prev;
                              const next = { ...prev };
                              delete next.namespace;
                              return next;
                            });
                          }}
                        />
                      )}
                      {fieldErrors.namespace ? (
                        <span
                          id="catalog-param-namespace-err"
                          className="catalog-field-error"
                          role="alert"
                        >
                          {fieldErrors.namespace}
                        </span>
                      ) : (
                        <span id="catalog-param-namespace-desc" className="meta">
                          {namespaceParamMeta?.description ||
                            'Target Kubernetes namespace for rendered resources'}
                        </span>
                      )}
                    </div>

                    {otherParams.map((param) => {
                      const inputId = `catalog-param-${param.name}`;
                      const errId = `${inputId}-err`;
                      const descId = `${inputId}-desc`;
                      const val = paramValues[param.name] ?? '';
                      const err = fieldErrors[param.name];
                      return (
                        <div key={param.name} className="form-field">
                          <label className="form-label" htmlFor={inputId}>
                            <span className="mono">{param.name}</span>
                            {param.required && (
                              <span className="catalog-required-badge">Required</span>
                            )}
                          </label>
                          {param.enum && param.enum.length > 0 ? (
                            <select
                              id={inputId}
                              value={val}
                              aria-invalid={Boolean(err)}
                              aria-describedby={
                                err ? errId : param.description ? descId : undefined
                              }
                              className={err ? 'input-invalid' : undefined}
                              onChange={(e) => {
                                const nextVal = e.target.value;
                                setParamValues((prev) => ({ ...prev, [param.name]: nextVal }));
                                setFieldErrors((prev) => {
                                  if (!prev[param.name]) return prev;
                                  const next = { ...prev };
                                  delete next[param.name];
                                  return next;
                                });
                              }}
                            >
                              {!param.required && <option value="">Select value</option>}
                              {param.enum.map((opt) => (
                                <option key={opt} value={opt}>
                                  {opt}
                                </option>
                              ))}
                            </select>
                          ) : (
                            <input
                              id={inputId}
                              type="text"
                              value={val}
                              placeholder={param.default || `Enter ${param.name}`}
                              aria-invalid={Boolean(err)}
                              aria-describedby={
                                err ? errId : param.description ? descId : undefined
                              }
                              className={err ? 'input-invalid' : undefined}
                              onChange={(e) => {
                                const nextVal = e.target.value;
                                setParamValues((prev) => ({ ...prev, [param.name]: nextVal }));
                                setFieldErrors((prev) => {
                                  if (!prev[param.name]) return prev;
                                  const next = { ...prev };
                                  delete next[param.name];
                                  return next;
                                });
                              }}
                            />
                          )}
                          {err ? (
                            <span id={errId} className="catalog-field-error" role="alert">
                              {err}
                            </span>
                          ) : param.description ? (
                            <span id={descId} className="meta">
                              {param.description}
                            </span>
                          ) : null}
                        </div>
                      );
                    })}
                  </div>

                  <div className="row">
                    <button type="submit" className="btn primary sm" disabled={rendering}>
                      <IconRefresh size={13} className="icon-sm" />
                      <span>{rendering ? 'Rendering' : 'Render GitOps YAML'}</span>
                    </button>
                    {renderResult && (
                      <span className="meta mono" role="status" aria-live="polite">
                        Pinned to {renderResult.pinnedRef}
                      </span>
                    )}
                  </div>
                </form>

                {renderError && (
                  <div className="callout callout-error" role="alert">
                    <span className="body-sm">{renderError}</span>
                  </div>
                )}
              </section>

              <section className="stack-sm catalog-section" aria-label="Rendered GitOps YAML">
                <div className="spread">
                  <div className="stack-xs min-w-0">
                    <h3>Rendered GitOps YAML</h3>
                    {renderResult?.pinnedRef && (
                      <span className="meta mono catalog-break-all">
                        {renderResult.pinnedRef}
                      </span>
                    )}
                  </div>
                  <div className="row row-tight">
                    <button
                      type="button"
                      className="btn primary sm"
                      onClick={() => void handleCopyYaml()}
                      disabled={!renderResult?.yaml}
                    >
                      {copiedYaml ? (
                        <IconCheck size={13} className="icon-sm" />
                      ) : (
                        <IconCopy size={13} className="icon-sm" />
                      )}
                      <span>{copiedYaml ? 'Copied' : 'Copy GitOps YAML'}</span>
                    </button>
                    <button
                      type="button"
                      className="btn quiet sm"
                      onClick={handleDownloadYaml}
                      disabled={!renderResult?.yaml}
                    >
                      <IconDownload size={13} className="icon-sm" />
                      <span>Download YAML</span>
                    </button>
                  </div>
                </div>

                {renderResult && splitYaml ? (
                  <div className="catalog-yaml-block">
                    {splitYaml.headerLines.length > 0 && (
                      <div className="catalog-yaml-provenance mono">
                        {splitYaml.headerLines.map((line, i) => (
                          <div key={i}>{line}</div>
                        ))}
                      </div>
                    )}
                    <pre className="catalog-yaml-body mono">{splitYaml.body}</pre>
                  </div>
                ) : (
                  <div className="mode-note">
                    <p className="meta">
                      Fill required parameters above and click Render GitOps YAML to generate provenance-pinned manifests.
                    </p>
                  </div>
                )}

                {detail.templateYaml && (
                  <details className="quiet-disclosure">
                    <summary>Raw template YAML</summary>
                    <pre className="code-block">{detail.templateYaml}</pre>
                  </details>
                )}
              </section>
            </>
          )}
        </div>
      </div>
    </div>
  );
}
