import type { ReactNode } from 'react';
import type { ViewKey } from '../urlState';

function Svg({ children, size = 16, className }: { children: ReactNode; size?: number; className?: string }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 16 16"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.5"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      className={className}
    >
      {children}
    </svg>
  );
}

export function BrandMark() {
  return (
    <svg width="18" height="18" viewBox="0 0 32 32" fill="none" aria-hidden="true">
      <rect width="32" height="32" rx="7" fill="#2563EB" />
      <path d="M14 11h6l-2 2h-4v-2ZM14 19h4l-2 2h-2v-2Z" fill="#1D4ED8" />
      <path d="M10 25V11l4-4h10l-4 4h-6v14h-4Z" fill="#FFFFFF" />
      <path d="M8 15h14l-4 4H8v-4Z" fill="#FFFFFF" />
    </svg>
  );
}

export function NavIcon({ view }: { view: ViewKey }) {
  switch (view) {
    case 'runs':
      return (
        <Svg>
          <path d="M2 3h7M2 8h5M2 13h7M10 5l4 3-4 3z" />
        </Svg>
      );
    case 'automations':
      return (
        <Svg>
          <path d="M2 2h4v4H2zM10 10h4v4h-4zM6 4h6v3m-8 2v3h6" />
        </Svg>
      );
    case 'upgrades':
      return (
        <Svg>
          <path d="M8 12V3.5" />
          <path d="M4.5 7L8 3.5 11.5 7" />
          <path d="M3 13.5h10" />
        </Svg>
      );
    case 'scorecard':
      return (
        <Svg>
          <path d="M2 14h12M3 11V8m5 3V5m5 6V2" />
        </Svg>
      );
    case 'memory':
      return (
        <Svg>
          <ellipse cx="8" cy="4" rx="5" ry="2" />
          <path d="M3 4v4c0 1.1 2.2 2 5 2s5-.9 5-2V4" />
          <path d="M3 8v4c0 1.1 2.2 2 5 2s5-.9 5-2V8" />
        </Svg>
      );
    case 'audit':
      return (
        <Svg>
          <rect x="3" y="2.5" width="10" height="11" rx="1.5" />
          <path d="M5.5 6h5M5.5 8.5h5M5.5 11h3" />
        </Svg>
      );
    case 'catalog':
      return (
        <Svg>
          <rect x="2.5" y="2.5" width="4.5" height="4.5" rx="1" />
          <rect x="9" y="2.5" width="4.5" height="4.5" rx="1" />
          <rect x="2.5" y="9" width="4.5" height="4.5" rx="1" />
          <rect x="9" y="9" width="4.5" height="4.5" rx="1" />
        </Svg>
      );
    case 'connectors':
      return (
        <Svg>
          <path d="M6.5 9.5l3-3" />
          <path d="M5 7L3.5 8.5a2.1 2.1 0 003 3L8 10" />
          <path d="M11 9l1.5-1.5a2.1 2.1 0 00-3-3L8 6" />
        </Svg>
      );
    case 'repositories':
      return (
        <Svg>
          <circle cx="5" cy="4" r="1.5" />
          <circle cx="5" cy="12" r="1.5" />
          <circle cx="11.5" cy="6.5" r="1.5" />
          <path d="M5 5.5v5M5 10.5c0-2 2.5-2.5 5-2.5" />
        </Svg>
      );
    case 'trustpolicies':
      return (
        <Svg>
          <path d="M8 2.2l5 2v3.6c0 3.2-2.1 5.2-5 6.2-2.9-1-5-3-5-6.2V4.2l5-2z" />
        </Svg>
      );
    case 'targetclusters':
      return (
        <Svg>
          <rect x="2.5" y="3" width="11" height="4" rx="1" />
          <rect x="2.5" y="9" width="11" height="4" rx="1" />
          <path d="M5 5h.01M5 11h.01" />
        </Svg>
      );
    case 'fleet':
      return (
        <Svg>
          <circle cx="8" cy="8" r="5.5" />
          <path d="M2.8 8h10.4M8 2.5c1.7 1.6 2.5 3.5 2.5 5.5S9.7 11.9 8 13.5C6.3 11.9 5.5 10 5.5 8S6.3 4.1 8 2.5z" />
        </Svg>
      );
  }
}

export function MenuIcon() {
  return (
    <Svg>
      <path d="M2.5 4.5h11M2.5 8h11M2.5 11.5h11" />
    </Svg>
  );
}

export function FilterIcon() {
  return (
    <Svg>
      <path d="M2 3h12L9 8.5v4l-2 1v-5z" />
    </Svg>
  );
}

export function SearchIcon() {
  return (
    <Svg>
      <circle cx="7" cy="7" r="4.5" />
      <path d="M10.5 10.5L13.5 13.5" />
    </Svg>
  );
}

export function SunIcon() {
  return (
    <Svg>
      <circle cx="8" cy="8" r="2.8" />
      <path d="M8 2v1.4M8 12.6V14M2 8h1.4M12.6 8H14M3.8 3.8l1 1M11.2 11.2l1 1M12.2 3.8l-1 1M4.8 11.2l-1 1" />
    </Svg>
  );
}

export function MoonIcon() {
  return (
    <Svg>
      <path d="M12.8 10.2A5.2 5.2 0 015.8 3.2 5.4 5.4 0 1012.8 10.2z" />
    </Svg>
  );
}

export function ExpandIcon() {
  return (
    <Svg size={16}>
      <path d="M9.5 2.5h4v4M6.5 13.5h-4v-4M13.5 2.5l-4 4M2.5 13.5l4-4" />
    </Svg>
  );
}

export function CloseIcon() {
  return (
    <Svg size={15}>
      <path d="M4 4l8 8M12 4l-8 8" />
    </Svg>
  );
}

export function BackIcon() {
  return (
    <Svg size={15}>
      <path d="M10 3.5L5.5 8 10 12.5" />
    </Svg>
  );
}
