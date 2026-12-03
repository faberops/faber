import { Component, type ErrorInfo, type ReactNode } from 'react';

interface ErrorBoundaryProps {
  children: ReactNode;
}

interface ErrorBoundaryState {
  error: Error | null;
}

export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { error: null };

  static getDerivedStateFromError(error: unknown): ErrorBoundaryState {
    return {
      error: error instanceof Error ? error : new Error(String(error || 'Unexpected render error')),
    };
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error('Proba render error:', error, info.componentStack);
  }

  render() {
    if (!this.state.error) {
      return this.props.children;
    }

    const message = this.state.error.message || 'An unexpected rendering error occurred.';

    return (
      <div className="error-boundary" role="alert">
        <div className="error-boundary-card">
          <div className="error-boundary-eyebrow mono">Proba console</div>
          <h1>Something went wrong</h1>
          <p className="error-boundary-copy">
            The console hit an unexpected rendering error. Reload the page to recover.
          </p>
          <pre className="error-boundary-detail mono">{message}</pre>
          <div className="error-boundary-actions">
            <button type="button" className="btn-primary btn-sm-h" onClick={() => window.location.reload()}>
              Reload
            </button>
            <button
              type="button"
              className="btn btn-sm-h"
              onClick={() => {
                window.location.hash = '#/runs';
                window.location.reload();
              }}
            >
              Reset to runs
            </button>
          </div>
        </div>
      </div>
    );
  }
}
