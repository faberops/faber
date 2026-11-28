import { useEffect, useRef, useState } from 'react';
import type { RunEvent } from '../types';

export type SSEStatus = 'connecting' | 'live' | 'reconnecting';

export interface LiveEventState {
  status: SSEStatus;
  eventCount: number;
  lastEvent: RunEvent | null;
}

const KNOWN_EVENTS = [
  'run.created',
  'run.started',
  'run.step',
  'run.verifying',
  'verifier.completed',
  'run.waiting_approval',
  'run.approved',
  'run.rejected',
  'run.approval_expired',
  'run.completed',
  'run.failed',
  'run.cancelled',
  'run.skipped',
  'run.updated',
  'pr.synced',
  'pr.state_changed',
  'route.executed',
];

export function useLiveEvents(onEvent?: (ev: RunEvent) => void): LiveEventState {
  const [status, setStatus] = useState<SSEStatus>('connecting');
  const [eventCount, setEventCount] = useState(0);
  const [lastEvent, setLastEvent] = useState<RunEvent | null>(null);
  const callbackRef = useRef(onEvent);
  callbackRef.current = onEvent;

  useEffect(() => {
    if (typeof EventSource === 'undefined') {
      return undefined;
    }

    const source = new EventSource('/api/v1/events');

    const handleFrame = (msg: MessageEvent<string>) => {
      try {
        const parsed = JSON.parse(msg.data) as RunEvent;
        setEventCount((n) => n + 1);
        setLastEvent(parsed);
        callbackRef.current?.(parsed);
      } catch {
        // ignore malformed frames
      }
    };

    source.onopen = () => {
      setStatus('live');
    };

    source.onerror = () => {
      setStatus('reconnecting');
    };

    source.onmessage = handleFrame;
    for (const evType of KNOWN_EVENTS) {
      source.addEventListener(evType, handleFrame as EventListener);
    }

    return () => {
      for (const evType of KNOWN_EVENTS) {
        source.removeEventListener(evType, handleFrame as EventListener);
      }
      source.close();
    };
  }, []);

  return { status, eventCount, lastEvent };
}
