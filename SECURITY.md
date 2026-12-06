# Security Policy

## Supported Versions

Only the latest stable release receives security updates.

## Security Scope and Trust Boundaries

nFPM assumes that the build host, operating system, filesystem, build
environment, and operator are trusted and not compromised. This applies to
both the CLI and the Go library. Defending a compromised build environment is
out of scope.

nFPM also trusts the inputs supplied by the operator: `nfpm.yaml`, CLI flags,
environment variables, templates, maintainer scripts, signing keys, and local
source files or staged trees. Operators and Go library integrators must establish
and enforce trust in the inputs they pass to nFPM. Do not rely on nFPM to safely
process arbitrary untrusted configuration or source trees.

A security vulnerability must be realistically exploitable and cross a trust
boundary. Examples include:

- A defect that exposes signing keys or secrets to an unauthorized party under
  the trusted build assumptions above.
- A defect in generated package metadata or installer logic that lets a
  lower-privileged local user escalate privileges or influence execution across
  a privilege boundary during installation of a package built from trusted
  inputs, such as an elevated installer action.

The following are outside the security scope:

- Running nFPM on a compromised host or build environment.
- Attacker-controlled configuration, flags, environment variables, templates,
  scripts, or local source files supplied to nFPM by the operator.
- Maintainer-authored package scripts or files running with the target package
  installer's privileges, and standard package-manager behavior at install time.
  Installer privileges depend on the package format and installation context.
- Local-only denial of service or resource exhaustion from malformed or large
  local inputs or configuration.

Issues without a realistic exploit or a crossed trust boundary are ordinary
bugs or hardening suggestions, not security advisories.

## Reporting a Vulnerability

Report suspected vulnerabilities privately through [GitHub Security
Advisories](https://github.com/goreleaser/nfpm/security/advisories/new). See
the [security page](https://github.com/goreleaser/nfpm/security) for more
information. Do not disclose suspected vulnerabilities in public issues.

Include the affected version, prerequisites, what the attacker controls, the
trust boundary crossed, the concrete impact, and a minimal safe reproduction
without real secrets.

Report ordinary bugs, hardening suggestions, and out-of-scope local issues in
[public issues](https://github.com/goreleaser/nfpm/issues/new/choose).
