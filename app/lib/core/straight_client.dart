import 'dart:async';
import 'dart:io';

import 'name_resolver.dart';

/// A client that finds a name's address itself, outside the machine's resolver,
/// and connects to it straight.
///
/// While the tunnel is up the machine asks the server's resolver for every name,
/// and the names the server carries lead into the tunnel. Whatever has to work
/// when the server does not answer (reading where the new server is, fetching an
/// update) needs a way that uses neither. The certificate is still checked
/// against the name, so reaching the address another way gives nobody anything.
HttpClient straightClient(
  NameResolver resolver, {
  Duration timeout = const Duration(seconds: 30),
}) {
  final client = HttpClient();
  // No proxy of the system's: the way is straight by its very name.
  client.findProxy = (_) => 'DIRECT';
  client.connectionFactory = (uri, proxyHost, proxyPort) =>
      _connectStraight(uri, resolver, timeout);
  return client;
}

Future<ConnectionTask<Socket>> _connectStraight(
  Uri uri,
  NameResolver resolver,
  Duration timeout,
) async {
  final addresses = await resolver.resolve(uri.host);
  Object? last;
  // One address that does not answer is followed by the next. Each gets a part
  // of the time, not all of it, or the first that stays silent would use it up.
  final each = Duration(milliseconds: timeout.inMilliseconds ~/ 3);
  for (final address in addresses) {
    try {
      final tcp = await Socket.connect(address, uri.port, timeout: each);
      if (uri.scheme != 'https') {
        return ConnectionTask.fromSocket(Future.value(tcp), tcp.destroy);
      }
      // The handshake is made here: the client does not make it for a
      // connection it did not open itself.
      return ConnectionTask.fromSocket(
        SecureSocket.secure(tcp, host: uri.host),
        tcp.destroy,
      );
    } on SocketException catch (e) {
      last = e;
    }
  }
  throw last ?? SocketException('Нет адреса для ${uri.host}');
}
