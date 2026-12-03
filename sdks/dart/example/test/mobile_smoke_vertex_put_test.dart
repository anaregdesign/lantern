import 'dart:convert';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:lantern_client/lantern_client.dart';

import '../integration_test/support/mobile_smoke_vertex_put.dart';

void main() {
  for (final (reason, retry) in [(5, true), (6, false)]) {
    test(
      'only a definite incomplete Search response repeats the seed ($reason)',
      () async {
        final server = await HttpServer.bind(InternetAddress.loopbackIPv4, 0);
        addTearDown(() => server.close(force: true));
        final requests = <List<int>>[];
        server.listen((request) async {
          requests.add(await request.expand((chunk) => chunk).toList());
          final response = request.response;
          if (requests.length == 1) {
            response
              ..statusCode = HttpStatus.preconditionFailed
              ..headers.contentType = ContentType.json
              ..write(
                jsonEncode({
                  'code': 'failed_precondition',
                  'details': [
                    {
                      'type': 'graph.v1.SearchErrorDetail',
                      'value': base64Encode([0x08, reason]),
                    },
                  ],
                }),
              );
          } else {
            response.headers.set(
              HttpHeaders.contentTypeHeader,
              'application/proto',
            );
            response.add([0x0a, 0x01, 0x01]);
          }
          await response.close();
        });
        final client = LanternClient.connect(
          Uri.parse('http://127.0.0.1:${server.port}'),
          allowInsecure: true,
          retryPolicy: const RetryPolicy(),
        );
        addTearDown(client.close);
        final pending = retryMobileSmokeVertexPut(
          () => client.putVertices([
            VertexInput(key: 'smoke:seed', value: VertexValue.nil()),
          ]),
        );
        if (retry) {
          expect((await pending).single.outcome, PutOutcome.appliedAndLive);
          expect(requests, hasLength(2));
          expect(requests.last, requests.first);
        } else {
          await expectLater(
            pending,
            throwsA(isA<LanternFailedPreconditionException>()),
          );
          expect(requests, hasLength(1));
        }
      },
    );
  }
}
