import 'dart:async';

import 'package:lantern_client/lantern_client.dart';

/// The smoke setup may run while a deferred Search footer is being selected.
/// This precondition is returned before the Vertex batch is committed, so the
/// same setup write can be submitted again within the original time budget.
Future<T> retryMobileSmokeVertexPut<T>(Future<T> Function() request) async {
  const timeout = Duration(seconds: 10);
  const interval = Duration(milliseconds: 100);
  final elapsed = Stopwatch()..start();
  while (true) {
    final remaining = timeout - elapsed.elapsed;
    if (remaining <= Duration.zero) {
      throw TimeoutException('Mobile smoke Vertex setup timed out', timeout);
    }
    try {
      return await request().timeout(remaining);
    } on LanternFailedPreconditionException catch (error) {
      if (error.searchReason != SearchErrorReason.searchIndexIncomplete ||
          timeout - elapsed.elapsed <= interval) {
        rethrow;
      }
      await Future<void>.delayed(interval);
    }
  }
}
