# OpenAI model adapter

`Client` uses the standard HTTP client to call the configured Responses
endpoint. Model construction uses the typed schema and response contract
from [LLM](../). The adapter builds the request and decodes structured
output. [Server provider](../../../server/provider/) and the
[example](example/) construct the adapter.
