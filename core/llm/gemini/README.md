# Gemini model adapter

`Client` uses the standard HTTP client and a configured Gemini endpoint.
Model construction uses the typed schema and response contract from
[LLM](../). The adapter maps the schema to the provider request and
decodes the structured response. [Server provider](../../../server/provider/)
and the [example](example/) construct the adapter.
