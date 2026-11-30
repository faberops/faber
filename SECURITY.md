# Security Policy

## Reporting a Vulnerability

If you discover a security vulnerability in `faber`, please do not open a public GitHub issue.

Report it privately using GitHub Security Advisories on `https://github.com/faberops/faber/security/advisories/new`. Include reproduction steps, affected component (controller, sandbox image, Helm chart, or Web GUI), and impact assessment.

## Security Boundaries

`faber` enforces defense-in-depth across four explicit trust boundaries:

1. **Untrusted Execution Plane (gVisor Sandbox)**:
   - Runs under `runtimeClassName: gvisor` as non-root uid/gid `1000` with `allowPrivilegeEscalation: false`, `capabilities.drop: [ALL]`, and `seccompProfile: RuntimeDefault`.
   - Sets `automountServiceAccountToken: false` and receives zero secrets or environment credentials.
   - Enforces an explicit empty `egress: []` NetworkPolicy blocking internet, RFC1918, and CGNAT/tailnet ranges. Ingress is limited to `faber-controller` on TCP `8080` and `9090`.
2. **Trusted Control Plane (`faber-controller`)**:
   - Runs as a distroless static non-root binary (uid/gid `65532`, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `drop: [ALL]`).
   - Reads `Secret` and `ConfigMap` objects only within its own namespace. Read-only Kubernetes inspection tools exposed to models unconditionally deny access to `Secret` resources even if a policy misconfigures a wildcard scope.
3. **Hard Diff Policy Gates**:
   - Every proposed repository change is checked inside the trusted controller against explicit path allowlists, denylists, file and line count caps, secret pattern scanners, protected workload guards, and sandbox validation exit status before any commit or Pull Request is created.
   - When `requireApproval: true` is configured, diff gates execute again on approval resume before creating a PR.
4. **Embedded Web GUI & Artifact API**:
   - Artifact downloads (`GET /api/v1/artifacts/{id}`) downgrade HTML, SVG, and JavaScript MIME types to `text/plain` with `X-Content-Type-Options: nosniff` and `Content-Security-Policy: default-src 'none'`.

## Verifying Release Signatures with Cosign

All multi-arch container images (`linux/amd64` and `linux/arm64`) and OCI Helm chart releases published from `github.com/faberops/faber` are signed with keyless Sigstore Cosign using GitHub Actions OIDC, and images carry Buildx SBOM and SLSA provenance attestations.

Verify `faber-controller` and `faber-sandbox` images:

```bash
cosign verify \
  --certificate-identity-regexp '^https://github\.com/faberops/faber/\.github/workflows/images\.yaml@refs/(tags/v.*|heads/main)$' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/faberops/faber-controller:v0.3.0

cosign verify \
  --certificate-identity-regexp '^https://github\.com/faberops/faber/\.github/workflows/images\.yaml@refs/(tags/v.*|heads/main)$' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/faberops/faber-sandbox:v0.3.0
```

Verify the OCI Helm chart:

```bash
cosign verify \
  --certificate-identity-regexp '^https://github\.com/faberops/faber/\.github/workflows/images\.yaml@refs/tags/v.*$' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/faberops/charts/faber:0.3.0
```
