# Anthropic model adapter

`Client` uses the standard HTTP client and a configured Anthropic endpoint.
Model construction uses the typed schema and response contract from
[LLM](../). The adapter builds the request, handles API errors, and
decodes the structured response. [Server provider](../../../server/provider/)
and the [example](example/) construct the adapter.
