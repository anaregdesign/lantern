# Graph query ranking

This package computes edge scores and selects bounded query results for the
RAM and durable graph views. Its degree heap uses the same total order for
retention and presentation. Edge weighting uses the BM25 kernel from Search.

The caller supplies live edge weights, corpus statistics, candidate degrees,
and key ordering for the admitted view. GraphCache and the pinned storage
reader collect those inputs. [Search](../../../search/) · [GraphCache](../../)
