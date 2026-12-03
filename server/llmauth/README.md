# `llmauth`

Builds HTTP clients or token sources with credentials for supported hosted LLM
providers. Credential adapters use Azure identity or Google OAuth packages and
provide the resulting transport to the Core LLM clients.

Provider composition selects and injects the mechanism from typed configuration.
[Core LLM](../../core/llm/README.md) [Provider](../provider/README.md)
