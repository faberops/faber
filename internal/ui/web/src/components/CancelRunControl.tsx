import { useState, type MouseEvent } from 'react';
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

  if (!isActivePhase(phase)) {
    return null;
  }

  const stop = (e: MouseEvent) => {
    e.stopPropagation();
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
      <span className="cancel-confirm-group" onClick={stop}>
        <button
          type="button"
          className="btn danger sm"
          disabled={submitting}
          onClick={(e) => void handleConfirm(e)}
        >
          {submitting ? 'Cancelling' : 'Confirm cancel'}
        </button>
        <button
          type="button"
          className="btn quiet sm"
          disabled={submitting}
          onClick={(e) => {
            e.stopPropagation();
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
      type="button"
      className="btn danger-quiet sm"
      onClick={(e) => {
        e.stopPropagation();
        setConfirming(true);
      }}
    >
      Cancel
    </button>
  );
}
