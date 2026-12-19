## 0.4.0

- **Breaking:** built on `material_ui`, `antinvestor_ui_core` 0.10.0 and
  `go_router` 18, with every other dependency at its latest version. Apps must
  import Material from `material_ui` too. Needs Flutter 3.47 or later.

## 0.3.1

- Keep the Flutter-upgraded `analysis_options.yaml` so publishing does not run from a dirty tree.

## 0.3.0

- Move to `antinvestor_ui_core` 0.8.0.

# Changelog

## 0.2.0

- Migrate to connect-dart 2 / protobuf 6: antinvestor_ui_core ^0.6.0, the 0.2.0 trustage API SDKs (event, runtime, signal, workflow), antinvestor_api_common ^2.0.0, connectrpc ^2.0.0, protobuf ^6.1.0, fixnum ^1.1.1.
- Resolve current analyzer lints (null-aware elements, braces in flow control).

## 0.1.1

- Depend on antinvestor_ui_core ^0.5.0.

## 0.1.0

- Generated Dart SDK from proto definitions

