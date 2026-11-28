import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import { APIError, triggerPolicyRun } from '../api';
import type {
  JSONSchemaObject,
  JSONSchemaProperty,
  PolicyView,
  TriggerRunResponse,
} from '../types';

interface TriggerRunModalProps {
  open: boolean;
  policies: PolicyView[];
  policiesLoading: boolean;
  initialPolicyName?: string;
  initialNamespace?: string;
  initialDryRun?: boolean;
  onClose: () => void;
  onStarted: (res: TriggerRunResponse) => void;
}

type InputMode = 'form' | 'json';

function parseInputSchema(raw: unknown): JSONSchemaObject | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    return null;
  }
  const obj = raw as JSONSchemaObject;
  if (!obj.properties || typeof obj.properties !== 'object') {
    return null;
  }
  return obj;
}

function primaryPropertyType(prop: JSONSchemaProperty): string {
  if (Array.isArray(prop.type)) {
    const nonNull = prop.type.find((t) => t !== 'null');
    return nonNull ?? 'string';
  }
  return prop.type ?? 'string';
}

function buildDefaultsFromSchema(schema: JSONSchemaObject | null): Record<string, unknown> {
  if (!schema?.properties) return {};
  const defaults: Record<string, unknown> = {};
  for (const [key, prop] of Object.entries(schema.properties)) {
    if (prop.default !== undefined) {
      defaults[key] = prop.default;
    } else if (primaryPropertyType(prop) === 'boolean') {
      defaults[key] = false;
    } else if (Array.isArray(prop.enum) && prop.enum.length > 0 && schema.required?.includes(key)) {
      defaults[key] = prop.enum[0];
    }
  }
  return defaults;
}

function policyKey(p: PolicyView): string {
  return `${p.namespace}/${p.name}`;
}

export function TriggerRunModal({
  open,
  policies,
  policiesLoading,
  initialPolicyName,
  initialNamespace,
  initialDryRun = true,
  onClose,
  onStarted,
}: TriggerRunModalProps) {
  const [selectedKey, setSelectedKey] = useState('');
  const [dryRun, setDryRun] = useState(initialDryRun);
  const [dedupeKey, setDedupeKey] = useState('');
  const [inputMode, setInputMode] = useState<InputMode>('form');
  const [formValues, setFormValues] = useState<Record<string, unknown>>({});
  const [rawJSON, setRawJSON] = useState('{}');
  const [jsonSyntaxError, setJsonSyntaxError] = useState<string | null>(null);
  const [submitError, setSubmitError] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);

  const policySelectRef = useRef<HTMLSelectElement | null>(null);
  const closeBtnRef = useRef<HTMLButtonElement | null>(null);

  const selectedPolicy = useMemo(
    () => policies.find((p) => policyKey(p) === selectedKey) ?? null,
    [policies, selectedKey],
  );

  const parsedSchema = useMemo(
    () => parseInputSchema(selectedPolicy?.spec.inputSchema),
    [selectedPolicy],
  );

  const schemaEntries = useMemo(
    () => (parsedSchema?.properties ? Object.entries(parsedSchema.properties) : []),
    [parsedSchema],
  );

  const requiredSet = useMemo(
    () => new Set(parsedSchema?.required ?? []),
    [parsedSchema],
  );

  const multiNamespace = useMemo(
    () => new Set(policies.map((p) => p.namespace)).size > 1,
    [policies],
  );

  // Initialize modal state whenever it opens.
  useEffect(() => {
    if (!open) return;
    setDryRun(initialDryRun);
    setDedupeKey('');
    setSubmitError(null);
    setJsonSyntaxError(null);

    let chosen: PolicyView | undefined;
    if (initialPolicyName) {
      chosen = policies.find(
        (p) =>
          p.name === initialPolicyName &&
          (!initialNamespace || p.namespace === initialNamespace),
      );
    }
    if (!chosen && policies.length > 0) {
      chosen = policies[0];
    }
    if (chosen) {
      setSelectedKey(policyKey(chosen));
      const schema = parseInputSchema(chosen.spec.inputSchema);
      const defaults = buildDefaultsFromSchema(schema);
      setFormValues(defaults);
      setRawJSON(JSON.stringify(defaults, null, 2));
      setInputMode(schema && Object.keys(schema.properties ?? {}).length > 0 ? 'form' : 'json');
    } else {
      setSelectedKey('');
      setFormValues({});
      setRawJSON('{}');
      setInputMode('json');
    }
  }, [open, initialPolicyName, initialNamespace, initialDryRun, policies]);

  // Move focus into dialog on open and lock background scroll.
  useEffect(() => {
    if (!open) return undefined;
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';

    const focusTimer = window.setTimeout(() => {
      if (policySelectRef.current) {
        policySelectRef.current.focus();
      } else {
        closeBtnRef.current?.focus();
      }
    }, 10);

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !submitting) {
        onClose();
      }
    };
    window.addEventListener('keydown', onKeyDown);

    return () => {
      window.clearTimeout(focusTimer);
      window.removeEventListener('keydown', onKeyDown);
      document.body.style.overflow = prevOverflow;
    };
  }, [open, submitting, onClose]);

  if (!open) return null;

  const handleSelectPolicy = (nextKey: string) => {
    setSelectedKey(nextKey);
    setSubmitError(null);
    setJsonSyntaxError(null);
    const nextPolicy = policies.find((p) => policyKey(p) === nextKey) ?? null;
    const schema = parseInputSchema(nextPolicy?.spec.inputSchema);
    const defaults = buildDefaultsFromSchema(schema);
    setFormValues(defaults);
    setRawJSON(JSON.stringify(defaults, null, 2));
    setInputMode(schema && Object.keys(schema.properties ?? {}).length > 0 ? 'form' : 'json');
  };

  const updateFormField = (name: string, value: unknown) => {
    setFormValues((prev) => {
      const next = { ...prev };
      if (value === undefined || value === '') {
        delete next[name];
      } else {
        next[name] = value;
      }
      setRawJSON(JSON.stringify(next, null, 2));
      setJsonSyntaxError(null);
      return next;
    });
  };

  const handleRawJSONChange = (nextText: string) => {
    setRawJSON(nextText);
    const trimmed = nextText.trim();
    if (!trimmed) {
      setJsonSyntaxError(null);
      setFormValues({});
      return;
    }
    try {
      const parsed = JSON.parse(trimmed) as unknown;
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        setFormValues(parsed as Record<string, unknown>);
      }
      setJsonSyntaxError(null);
    } catch (err) {
      setJsonSyntaxError(err instanceof Error ? err.message : 'Invalid JSON syntax');
    }
  };

  const handleFormatJSON = () => {
    const trimmed = rawJSON.trim();
    if (!trimmed) {
      setRawJSON('{}');
      setJsonSyntaxError(null);
      return;
    }
    try {
      const parsed = JSON.parse(trimmed) as unknown;
      setRawJSON(JSON.stringify(parsed, null, 2));
      setJsonSyntaxError(null);
    } catch (err) {
      setJsonSyntaxError(err instanceof Error ? err.message : 'Invalid JSON syntax');
    }
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!selectedPolicy || submitting) return;

    setSubmitError(null);

    let inputPayload: unknown = undefined;
    const trimmedJSON = rawJSON.trim();
    if (trimmedJSON.length > 0) {
      try {
        inputPayload = JSON.parse(trimmedJSON) as unknown;
      } catch (err) {
        setJsonSyntaxError(err instanceof Error ? err.message : 'Invalid JSON syntax');
        setInputMode('json');
        return;
      }
    }

    setSubmitting(true);
    try {
      const res = await triggerPolicyRun(selectedPolicy.name, {
        namespace: selectedPolicy.namespace,
        input: inputPayload,
        dryRun,
        dedupeKey: dedupeKey.trim() || undefined,
      });
      onStarted(res);
    } catch (err) {
      if (err instanceof APIError) {
        setSubmitError(err.message);
      } else {
        setSubmitError(err instanceof Error ? err.message : 'Failed to trigger run');
      }
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div
      className="modal-backdrop"
      role="presentation"
      onClick={() => {
        if (!submitting) onClose();
      }}
    >
      <div
        className="modal-dialog"
        role="dialog"
        aria-modal="true"
        aria-labelledby="trigger-run-modal-title"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="modal-header">
          <div>
            <h2 id="trigger-run-modal-title">Trigger MaintenancePolicy Run</h2>
            <p className="muted small">
              Interactive runs skip settleWindow and open directly in live SSE inspection.
            </p>
          </div>
          <button
            ref={closeBtnRef}
            type="button"
            className="btn btn-ghost btn-xs"
            onClick={onClose}
            disabled={submitting}
            aria-label="Close modal"
          >
            Close
          </button>
        </div>

        <form className="modal-body stack-md" onSubmit={(e) => void handleSubmit(e)}>
          {policiesLoading && policies.length === 0 ? (
            <div className="empty-state">Loading cluster policies</div>
          ) : policies.length === 0 ? (
            <div className="error-banner compact">
              No MaintenancePolicy resources are currently available to trigger.
            </div>
          ) : (
            <>
              <div className="modal-field-row">
                <label className="field">
                  <span>MaintenancePolicy</span>
                  <select
                    ref={policySelectRef}
                    value={selectedKey}
                    onChange={(e) => handleSelectPolicy(e.target.value)}
                    disabled={submitting}
                  >
                    {policies.map((p) => (
                      <option key={policyKey(p)} value={policyKey(p)}>
                        {multiNamespace ? `${p.namespace}/${p.name}` : p.name}
                        {p.spec.tools?.sandbox?.enabled ? ' (Tier 1)' : ' (Tier 0)'}
                        {p.spec.suspended ? ' [Suspended]' : ''}
                      </option>
                    ))}
                  </select>
                </label>

                <label className="field">
                  <span>Custom dedupeKey (optional)</span>
                  <input
                    type="text"
                    value={dedupeKey}
                    onChange={(e) => setDedupeKey(e.target.value)}
                    placeholder={
                      selectedPolicy?.spec.policy?.dedupeKey
                        ? `CEL default: ${selectedPolicy.spec.policy.dedupeKey}`
                        : 'Optional deduplication key'
                    }
                    disabled={submitting}
                  />
                </label>
              </div>

              {selectedPolicy && (
                <div className="policy-mini-meta mono xs">
                  <span>repo: {selectedPolicy.spec.repositoryRef.name}</span>
                  <span>model: {selectedPolicy.spec.model.primary}</span>
                  {selectedPolicy.spec.model.verifier && (
                    <span>verifier: {selectedPolicy.spec.model.verifier}</span>
                  )}
                  {selectedPolicy.spec.suspended && (
                    <span className="text-amber">auto-triggers paused, manual run allowed</span>
                  )}
                </div>
              )}

              <div className="stack-xs">
                <span className="field-label">Execution mode</span>
                <div className="segmented-control" role="group" aria-label="Execution mode">
                  <button
                    type="button"
                    className={`segment-btn ${dryRun ? 'active-safe' : ''}`}
                    aria-pressed={dryRun}
                    onClick={() => setDryRun(true)}
                    disabled={submitting}
                  >
                    Dry Run (Safe)
                  </button>
                  <button
                    type="button"
                    className={`segment-btn ${!dryRun ? 'active-live' : ''}`}
                    aria-pressed={!dryRun}
                    onClick={() => setDryRun(false)}
                    disabled={submitting}
                  >
                    Live Run
                  </button>
                </div>
                <div className={`mode-hint ${dryRun ? 'mode-hint-safe' : 'mode-hint-live'}`}>
                  {dryRun
                    ? 'Runs investigation, sandbox validation and diff gates without creating or updating a GitHub pull request.'
                    : 'Executes configured post-run routes and may open or update a signed GitHub pull request when gates and verifier pass.'}
                </div>
              </div>

              <div className="stack-xs">
                <div className="row-between wrap">
                  <span className="field-label">
                    Run input {schemaEntries.length > 0 ? '(driven by policy inputSchema)' : '(JSON)'}
                  </span>
                  <div className="row-actions">
                    {schemaEntries.length > 0 && (
                      <div className="mini-tabs" role="tablist" aria-label="Input editor mode">
                        <button
                          type="button"
                          role="tab"
                          aria-selected={inputMode === 'form'}
                          className={`mini-tab ${inputMode === 'form' ? 'active' : ''}`}
                          onClick={() => setInputMode('form')}
                        >
                          Form ({schemaEntries.length})
                        </button>
                        <button
                          type="button"
                          role="tab"
                          aria-selected={inputMode === 'json'}
                          className={`mini-tab ${inputMode === 'json' ? 'active' : ''}`}
                          onClick={() => setInputMode('json')}
                        >
                          Raw JSON
                        </button>
                      </div>
                    )}
                    {inputMode === 'json' && (
                      <button
                        type="button"
                        className="btn btn-ghost btn-xs"
                        onClick={handleFormatJSON}
                        disabled={submitting}
                      >
                        Format JSON
                      </button>
                    )}
                  </div>
                </div>

                {inputMode === 'form' && schemaEntries.length > 0 ? (
                  <div className="schema-form-grid">
                    {schemaEntries.map(([fieldName, prop]) => {
                      const propType = primaryPropertyType(prop);
                      const isReq = requiredSet.has(fieldName);
                      const currentVal = formValues[fieldName];

                      if (propType === 'boolean') {
                        return (
                          <label key={fieldName} className="schema-checkbox-row">
                            <input
                              type="checkbox"
                              checked={Boolean(currentVal)}
                              onChange={(e) => updateFormField(fieldName, e.target.checked)}
                              disabled={submitting}
                            />
                            <span className="stack-xs">
                              <span className="mono small">
                                {fieldName}
                                {isReq && <span className="req-star"> *</span>}
                                <span className="muted xs"> (boolean)</span>
                              </span>
                              {prop.description && (
                                <span className="muted xs">{prop.description}</span>
                              )}
                            </span>
                          </label>
                        );
                      }

                      if (Array.isArray(prop.enum) && prop.enum.length > 0) {
                        return (
                          <label key={fieldName} className="field">
                            <span className="mono">
                              {fieldName}
                              {isReq && <span className="req-star"> *</span>}
                            </span>
                            <select
                              value={currentVal === undefined ? '' : String(currentVal)}
                              onChange={(e) => {
                                const raw = e.target.value;
                                if (!raw) {
                                  updateFormField(fieldName, undefined);
                                  return;
                                }
                                const matched = prop.enum!.find((v) => String(v) === raw);
                                updateFormField(fieldName, matched ?? raw);
                              }}
                              required={isReq}
                              disabled={submitting}
                            >
                              {!isReq && <option value="">Select value</option>}
                              {prop.enum.map((opt) => (
                                <option key={String(opt)} value={String(opt)}>
                                  {String(opt)}
                                </option>
                              ))}
                            </select>
                            {prop.description && (
                              <span className="muted xs">{prop.description}</span>
                            )}
                          </label>
                        );
                      }

                      if (propType === 'integer' || propType === 'number') {
                        return (
                          <label key={fieldName} className="field">
                            <span className="mono">
                              {fieldName}
                              {isReq && <span className="req-star"> *</span>}
                              <span className="muted xs"> ({propType})</span>
                            </span>
                            <input
                              type="number"
                              step={propType === 'integer' ? 1 : 'any'}
                              min={prop.minimum}
                              max={prop.maximum}
                              value={currentVal === undefined ? '' : String(currentVal)}
                              onChange={(e) => {
                                const v = e.target.value;
                                if (v === '') {
                                  updateFormField(fieldName, undefined);
                                  return;
                                }
                                const parsedNum =
                                  propType === 'integer'
                                    ? Number.parseInt(v, 10)
                                    : Number.parseFloat(v);
                                if (!Number.isNaN(parsedNum)) {
                                  updateFormField(fieldName, parsedNum);
                                }
                              }}
                              required={isReq}
                              disabled={submitting}
                            />
                            {prop.description && (
                              <span className="muted xs">{prop.description}</span>
                            )}
                          </label>
                        );
                      }

                      if (propType === 'array' || propType === 'object') {
                        const serialized =
                          currentVal === undefined
                            ? ''
                            : typeof currentVal === 'string'
                              ? currentVal
                              : JSON.stringify(currentVal);
                        return (
                          <label key={fieldName} className="field">
                            <span className="mono">
                              {fieldName}
                              {isReq && <span className="req-star"> *</span>}
                              <span className="muted xs"> ({propType} JSON)</span>
                            </span>
                            <input
                              type="text"
                              className="mono"
                              value={serialized}
                              placeholder={propType === 'array' ? '["item"]' : '{}'}
                              onChange={(e) => {
                                const text = e.target.value.trim();
                                if (!text) {
                                  updateFormField(fieldName, undefined);
                                  return;
                                }
                                try {
                                  updateFormField(fieldName, JSON.parse(text));
                                } catch {
                                  updateFormField(fieldName, text);
                                }
                              }}
                              required={isReq}
                              disabled={submitting}
                            />
                            {prop.description && (
                              <span className="muted xs">{prop.description}</span>
                            )}
                          </label>
                        );
                      }

                      return (
                        <label key={fieldName} className="field">
                          <span className="mono">
                            {fieldName}
                            {isReq && <span className="req-star"> *</span>}
                          </span>
                          <input
                            type="text"
                            value={currentVal === undefined ? '' : String(currentVal)}
                            onChange={(e) => updateFormField(fieldName, e.target.value)}
                            placeholder={prop.description || `Enter ${fieldName}`}
                            required={isReq}
                            disabled={submitting}
                          />
                          {prop.description && (
                            <span className="muted xs">{prop.description}</span>
                          )}
                        </label>
                      );
                    })}
                  </div>
                ) : (
                  <div className="stack-xs">
                    <textarea
                      className={`json-editor mono ${jsonSyntaxError ? 'input-invalid' : ''}`}
                      rows={7}
                      value={rawJSON}
                      onChange={(e) => handleRawJSONChange(e.target.value)}
                      spellCheck={false}
                      disabled={submitting}
                      aria-label="Run input JSON"
                    />
                    <div className="row-between xs mono">
                      {jsonSyntaxError ? (
                        <span className="text-rose">JSON syntax error: {jsonSyntaxError}</span>
                      ) : (
                        <span className="text-emerald">Valid JSON payload</span>
                      )}
                      <span className="muted">Synced with form fields</span>
                    </div>
                  </div>
                )}
              </div>

              {submitError && (
                <div className="error-banner compact" role="alert">
                  <strong>Validation or launch error:</strong> {submitError}
                </div>
              )}
            </>
          )}

          <div className="modal-footer">
            <button
              type="button"
              className="btn btn-ghost"
              onClick={onClose}
              disabled={submitting}
            >
              Cancel
            </button>
            <button
              type="submit"
              className={`btn ${dryRun ? 'btn-primary' : 'btn-live'}`}
              disabled={submitting || !selectedPolicy || Boolean(jsonSyntaxError)}
            >
              {submitting
                ? 'Starting run'
                : dryRun
                  ? 'Start Dry Run'
                  : 'Start Live Run'}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
