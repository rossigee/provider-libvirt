# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [v0.13.6] - 2026-12-25

### Fixed

- ProviderConfig logs and Ready condition messages redact libvirt URI userinfo so SSH/TLS passwords are not written to events or status.
- Webhook server certificate directory is taken from `WEBHOOK_TLS_CERT_DIR` instead of the controller-runtime default path.

### Changed

- Built with Go 1.27.5 (previously 1.27.4). Makefile `GO_REQUIRED_VERSION` now matches the workflow Go version.
- Go module dependencies refreshed. `crossplane-runtime/v2` remains on the rossigee fork `v2.5.0-dev-5` pin. `k8s.io/{api,apimachinery,client-go}` stay on v0.37.3 because controller-runtime v0.25.3 uses structured-merge-diff/v6 and does not compile against Kubernetes 0.38.
