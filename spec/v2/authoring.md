# Workflow-owned actions

Use `schema: flows/v2` and `actions: {module: ./actions}` to package one Go executable with a workflow. See `examples/workflow-actions` under `flows spec path --version 2` for a runnable example. The v1 workflow authoring guide and shared-tool schema are available under `flows spec path --version 1`.

- Put `go.mod`, the executable's Go source, and `actions.json` in the declared directory. Keep helper packages and embedded assets inside the module. Flows supplies the SDK from its installed copy or the verified archive payload.
- List SDK operations in `actions.json` with unique IDs such as `local.format`. Declare optional `required_clis` and `credentials` at the top level using the same entries as a shared tool manifest. Keep secrets in the existing credential store or environment.
- Embed `actions.json` and pass it to `sdk.ServeActions` with one handler for each declared operation. Reference those operations with `uses: local.format`. A nested workflow resolves actions from its own declaration. Continue using catalog IDs for shared tools and built-ins.
- Run `flows validate "<directory>" --json --check-dependencies` for the workflow package. This reads the static contract and checks declared prerequisites. Import the directory with `flows import "<directory>"`. Flows builds the module during workflow preparation and displays compiler and contract errors on the owning workflow.
- Export the workflow from the desktop to share its sources and SDK in a `.flows` archive. The recipient needs Go and any declared prerequisites. Third-party Go modules must be available to the recipient through the Go module cache, a proxy, or vendored sources.
