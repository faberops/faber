import { useEffect, useRef, useState, type KeyboardEvent, type MouseEvent } from 'react';
import { isActivePhase } from '../api';

export function CancelRunControl({
  runId,
  phase,
  onCancel,
}: {
  runId: string;
  phase?: string;
  onCancel: (runId: string) => Promise<void>;
}) {
  const [confirming, setConfirming] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const cancelBtnRef = useRef<HTMLButtonElement | null>(null);
  const keepBtnRef = useRef<HTMLButtonElement | null>(null);
  const shouldRestoreFocusRef = useRef(false);

  useEffect(() => {
    if (confirming) {
      keepBtnRef.current?.focus();
    } else if (shouldRestoreFocusRef.current) {
      shouldRestoreFocusRef.current = false;
      cancelBtnRef.current?.focus();
    }
  }, [confirming]);

  if (!isActivePhase(phase)) {
    return null;
  }

  const stop = (e: MouseEvent) => {
    e.stopPropagation();
  };

  const handleGroupKeyDown = (e: KeyboardEvent) => {
    if (e.key === 'Escape' && !submitting) {
      e.preventDefault();
      e.stopPropagation();
      shouldRestoreFocusRef.current = true;
      setConfirming(false);
    }
  };

  const handleConfirm = async (e: MouseEvent) => {
    e.stopPropagation();
    if (submitting) return;
    setSubmitting(true);
    try {
      await onCancel(runId);
      setConfirming(false);
    } finally {
      setSubmitting(false);
    }
  };

  if (confirming) {
    return (
      <span
        className="cancel-confirm-group"
        role="group"
        aria-label={`Confirm cancel run ${runId}`}
        onClick={stop}
        onKeyDown={handleGroupKeyDown}
      >
        <button
          type="button"
          className="btn danger sm"
          disabled={submitting}
          onClick={(e) => void handleConfirm(e)}
        >
          {submitting ? 'Cancelling' : 'Confirm cancel'}
        </button>
        <button
          ref={keepBtnRef}
          type="button"
          className="btn quiet sm"
          disabled={submitting}
          onClick={(e) => {
            e.stopPropagation();
            shouldRestoreFocusRef.current = true;
            setConfirming(false);
          }}
        >
          Keep
        </button>
      </span>
    );
  }

  return (
    <button
      ref={cancelBtnRef}
      type="button"
      className="btn danger-quiet sm"
      aria-label={`Cancel run ${runId}`}
      onClick={(e) => {
        e.stopPropagation();
        setConfirming(true);
      }}
    >
      Cancel
    </button>
  );
}
