# Structured-output models

`Model` and `Response` define the backend-independent contract.
Schema generation derives a structured-output schema from a Go type.
JSON decoding and shared API errors provide the common adapter boundary.

The package uses the standard library. The [Anthropic](anthropic/),
[Gemini](gemini/), and [OpenAI](openai/) adapters depend on this package.
[Server provider](../../server/provider/) selects the configured adapter.
