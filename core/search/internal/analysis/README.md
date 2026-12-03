# Search text analysis

The analyzer converts text into tokens consumed by the RAM and disk search
indexes. Its pipeline applies normalizers, a tokenizer, and token filters in
order. The script-aware tokenizer and analyzer prepare primary words and
auxiliary grams, including the asymmetric query-only recall channel.

The package uses the standard library and the Unicode routines in
`golang.org/x/text`. The Search package owns postings, scoring, and the
decision to widen terms during a match. It uses the script classification
here, and uses the built-in analyzer identity to qualify bounded preparation.
[Search](../../)
