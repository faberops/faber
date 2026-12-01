import { useEffect, useRef, useState } from 'react';
import {
  buildCatalogPath,
  copyToClipboard,
  downloadTextFile,
  fetchCatalog,
  fetchCatalogPack,
  isAbortError,
  isPlainLeftClick,
  renderCatalogPack,
} from '../api';
import { useDialogA11y } from '../hooks/useDialogA11y';
import type {
  CatalogIndexEntry,
  CatalogPackDetailResponse,
  CatalogRenderResponse,
} from '../types';
import { CatalogTierBadge, CopyButton } from './Badges';
import { IconClose, IconDownload, IconExternal } from './Icons';

export function PolicyCatalogModal({
  open,
  defaultNamespace,
  onClose,
  onNavigateCatalog,
  onCopied,
}: {
  open: boolean;
  defaultNamespace?: string;
  onClose: () => void;
  onNavigateCatalog: (path: string) => void;
  onCopied: (label: string) => void;
}) {
  const [recipes, setRecipes] = useState<CatalogIndexEntry[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [selectedName, setSelectedName] = useState<string>('');

  const [detail, setDetail] = useState<CatalogPackDetailResponse | null>(null);
  const [rendered, setRendered] = useState<CatalogRenderResponse | null>(null);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detailError, setDetailError] = useState<string | null>(null);

  const dialogRef = useRef<HTMLDivElement | null>(null);
  const closeBtnRef = useRef<HTMLButtonElement | null>(null);
  const listSeqRef = useRef(0);
  const listAbortRef = useRef<AbortController | null>(null);
  const detailSeqRef = useRef(0);
  const detailAbortRef = useRef<AbortController | null>(null);

  useDialogA11y({
    open,
    dialogRef,
    initialFocusRef: closeBtnRef,
    onClose,
  });

  useEffect(() => {
    if (!open) return undefined;
    if (recipes.length > 0) return undefined;

    listAbortRef.current?.abort();
    const controller = new AbortController();
    listAbortRef.current = controller;
    const seq = ++listSeqRef.current;

    setLoading(true);
    setError(null);
    fetchCatalog({ category: 'recipes' }, controller.signal)
      .then((res) => {
        if (seq !== listSeqRef.current || controller.signal.aborted) return;
        setRecipes(res.items);
        if (res.items.length > 0) {
          setSelectedName((prev) => prev || res.items[0].name);
        }
      })
      .catch((err) => {
        if (seq !== listSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
        setError(err instanceof Error ? err.message : 'Failed to load catalog recipes');
      })
      .finally(() => {
        if (seq === listSeqRef.current) {
          setLoading(false);
        }
      });

    return () => {
      controller.abort();
    };
  }, [open, recipes.length]);

  const activeRecipe =
    recipes.find((p) => p.name === selectedName) ?? recipes[0] ?? null;

  useEffect(() => {
    if (!open || !activeRecipe) return undefined;

    detailAbortRef.current?.abort();
    const controller = new AbortController();
    detailAbortRef.current = controller;
    const seq = ++detailSeqRef.current;

    setDetailLoading(true);
    setDetailError(null);
    setDetail(null);
    setRendered(null);

    fetchCatalogPack('recipes', activeRecipe.name, activeRecipe.source, controller.signal)
      .then(async (packDetail) => {
        if (seq !== detailSeqRef.current || controller.signal.aborted) return;
        setDetail(packDetail);
        const params: Record<string, string> = {};
        const ns = defaultNamespace?.trim() || 'faber';
        for (const p of packDetail.parameters) {
          const val =
            p.name === 'namespace'
              ? ns
              : p.default || (p.enum && p.enum.length > 0 ? p.enum[0] : '');
          if (val) {
            params[p.name] = val;
          }
        }
        const missingRequired = packDetail.parameters.some(
          (p) => p.required && !params[p.name],
        );
        if (!missingRequired) {
          const renderRes = await renderCatalogPack(
            {
              category: 'recipes',
              name: packDetail.name,
              source: packDetail.source || undefined,
              namespace: ns,
              params,
            },
            controller.signal,
          );
          if (seq !== detailSeqRef.current || controller.signal.aborted) return;
          setRendered(renderRes);
        }
      })
      .catch((err) => {
        if (seq !== detailSeqRef.current || controller.signal.aborted || isAbortError(err)) return;
        setDetailError(err instanceof Error ? err.message : 'Failed to load recipe details');
      })
      .finally(() => {
        if (seq === detailSeqRef.current) {
          setDetailLoading(false);
        }
      });

    return () => {
      controller.abort();
    };
  }, [open, activeRecipe, defaultNamespace]);

  if (!open) return null;

  const activeYaml = rendered?.yaml ?? detail?.templateYaml ?? '';
  const activeRbac = rendered?.rbacDelta ?? detail?.rbacDelta;
  const fullCatalogHref = '/catalog';
  const packCatalogHref = activeRecipe
    ? buildCatalogPath({ tab: 'recipes', pack: `recipes/${activeRecipe.name}` })
    : fullCatalogHref;

  const handleCopyActiveYAML = async () => {
    if (!activeRecipe || !activeYaml) return;
    const ok = await copyToClipboard(activeYaml);
    if (ok) {
      onCopied(`${activeRecipe.id} GitOps YAML`);
    }
  };

  const handleDownloadActiveYAML = () => {
    if (!activeRecipe || !activeYaml) return;
    const safeName = `recipes-${activeRecipe.name}.yaml`.replace(/[^a-zA-Z0-9._-]/g, '-');
    downloadTextFile(safeName, activeYaml);
    onCopied(`Downloaded ${safeName}`);
  };

  return (
    <div className="modal-backdrop" role="presentation" onClick={onClose}>
      <div
        ref={dialogRef}
        className="modal-dialog modal-dialog-wide"
        role="dialog"
        aria-modal="true"
        aria-labelledby="policy-catalog-title"
        tabIndex={-1}
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <div className="stack-xs min-w-0">
            <h2 id="policy-catalog-title">Policy catalog</h2>
            <p className="meta">
              Catalog recipes with provenance-pinned GitOps YAML and Helm RBAC deltas.
            </p>
          </div>
          <div className="row row-tight">
            <a
              href={fullCatalogHref}
              className="btn quiet sm"
              onClick={(e) => {
                if (isPlainLeftClick(e)) {
                  e.preventDefault();
                  onNavigateCatalog(fullCatalogHref);
                }
              }}
            >
              <span>Full Catalog</span>
              <IconExternal size={12} className="icon-xs" />
            </a>
            <button
              ref={closeBtnRef}
              type="button"
              className="modal-close"
              onClick={onClose}
              aria-label="Close modal"
            >
              <IconClose size={16} className="icon" />
            </button>
          </div>
        </div>

        <div className="modal-body stack-md">
          {error && (
            <div className="callout callout-error" role="alert">
              <span className="body-sm">{error}</span>
            </div>
          )}

          {loading && recipes.length === 0 ? (
            <p className="meta" role="status" aria-live="polite">
              Loading catalog recipes
            </p>
          ) : (
            <>
              <div className="catalog-list" role="listbox" aria-label="Catalog recipes">
                {recipes.map((recipe) => {
                  const isSelected = activeRecipe?.name === recipe.name;
                  return (
                    <div
                      key={`${recipe.source || 'core'}:${recipe.id}`}
                      className={`catalog-row ${isSelected ? 'is-selected' : ''}`}
                    >
                      <button
                        type="button"
                        role="option"
                        aria-selected={isSelected}
                        className="catalog-row-trigger"
                        onClick={() => setSelectedName(recipe.name)}
                      >
                        <div className="stack-xs min-w-0">
                          <div className="row row-snug">
                            <span className="label-xs-strong">{recipe.title}</span>
                            <span className="meta mono">{recipe.name}</span>
                            <CatalogTierBadge
                              tier={recipe.tier}
                              defaultTrustMode={recipe.defaultTrustMode}
                            />
                          </div>
                          <p className="meta">{recipe.description}</p>
                        </div>
                      </button>
                    </div>
                  );
                })}
              </div>

              {activeRecipe && (
                <div className="stack-md catalog-detail">
                  <div className="spread">
                    <div className="stack-xs min-w-0">
                      <h3>{activeRecipe.title}</h3>
                      <div className="meta meta-pairs mono">
                        <span>{activeRecipe.id}</span>
                        <span>v{activeRecipe.version}</span>
                        {activeRecipe.source && <span>source {activeRecipe.source}</span>}
                      </div>
                    </div>
                    <div className="row row-tight">
                      <a
                        href={packCatalogHref}
                        className="btn quiet sm"
                        onClick={(e) => {
                          if (isPlainLeftClick(e)) {
                            e.preventDefault();
                            onNavigateCatalog(packCatalogHref);
                          }
                        }}
                      >
                        Customize params
                      </a>
                      <button
                        type="button"
                        className="btn quiet sm"
                        onClick={handleDownloadActiveYAML}
                        disabled={!activeYaml}
                      >
                        <IconDownload size={13} className="icon-sm" />
                        <span>Download</span>
                      </button>
                      <button
                        type="button"
                        className="btn primary sm"
                        onClick={() => void handleCopyActiveYAML()}
                        disabled={!activeYaml}
                      >
                        Copy GitOps YAML
                      </button>
                    </div>
                  </div>

                  {detailError && (
                    <div className="callout callout-error" role="alert">
                      <span className="body-sm">{detailError}</span>
                    </div>
                  )}

                  {detailLoading ? (
                    <p className="meta" role="status" aria-live="polite">
                      Rendering GitOps YAML
                    </p>
                  ) : (
                    <>
                      {activeYaml && <pre className="code-block">{activeYaml}</pre>}

                      <div className="stack-xs">
                        <div className="spread">
                          <span className="eyebrow">Required Helm RBAC</span>
                          {activeRbac?.helmRbacValues && (
                            <CopyButton
                              text={activeRbac.helmRbacValues}
                              label="Copy RBAC"
                              onCopied={onCopied}
                            />
                          )}
                        </div>
                        {activeRbac?.helmRbacValues ? (
                          <pre className="code-block">{activeRbac.helmRbacValues}</pre>
                        ) : (
                          <p className="meta">
                            No extra ClusterRole rules required beyond the default Helm chart RBAC.
                          </p>
                        )}
                      </div>
                    </>
                  )}
                </div>
              )}
            </>
          )}
        </div>
      </div>
    </div>
  );
}
