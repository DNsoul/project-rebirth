import 'dart:convert';
import 'dart:io';

import '../../core/platform.dart';
import 'windows_tunnel.dart'
    show
        RunProcess,
        machineFolder,
        powershellArguments,
        protectFolder,
        runProcess;

/// Name-resolution policy for the machine.
///
/// The split between sites that go through the tunnel and sites that do not is
/// made by the server's resolver, so it has to be the only one asked. Windows
/// otherwise asks every network adapter's resolver at once and uses whichever
/// answers first, which would let the ordinary connection decide. A rule in the
/// name resolution policy table that covers every name (the root, ".") says
/// "ask this one".
///
/// The rule carries a comment that marks it as ours, so removing it never
/// touches anyone else's.
class WindowsDnsGuard implements DnsGuard {
  WindowsDnsGuard({
    RunProcess? run,
    this.retryAfter = const Duration(milliseconds: 500),
  }) : _run = run ?? runProcess;

  final Duration retryAfter;

  static const marker = 'awg-rotator';

  final RunProcess _run;

  Future<void> _powershell(String script) async {
    final r = await _run('powershell.exe', powershellArguments(script));
    if (r.exitCode != 0) {
      throw StateError(
        'Не удалось изменить правила разрешения имён. Повторите попытку. (${'${r.stderr}'.trim()})',
      );
    }
  }

  @override
  Future<void> enable(String server) async {
    if (!RegExp(r'^[0-9.]{7,15}$').hasMatch(server)) {
      throw ArgumentError('not an address: $server');
    }
    await _powershell(
      '$_removeOurs; '
      "Add-DnsClientNrptRule -Namespace '.' -NameServers '$server' -Comment '$marker' -DisplayName '$marker'; "
      'Clear-DnsClientCache',
    );
  }

  /// A rule left behind when the tunnel is gone leaves the machine without names
  /// at all, so a failure is not taken for an answer the first time.
  @override
  Future<void> disable() async {
    for (var left = 2; ; left--) {
      try {
        await _powershell('$_removeOurs; Clear-DnsClientCache');
        return;
      } on StateError {
        if (left == 0) rethrow;
        await Future<void>.delayed(retryAfter);
      }
    }
  }

  static const _removeOurs =
      "Get-DnsClientNrptRule | Where-Object { \$_.Comment -eq '$marker' } | "
      'Remove-DnsClientNrptRule -Force';
}

/// The machine's identifier, which stays the same when the app is reinstalled.
class WindowsMachineId implements MachineIdSource {
  WindowsMachineId({RunProcess? run}) : _run = run ?? runProcess;

  final RunProcess _run;

  @override
  Future<String> machineId() async {
    final r = await _run('reg.exe', [
      'query',
      r'HKLM\SOFTWARE\Microsoft\Cryptography',
      '/v',
      'MachineGuid',
    ]);
    final id = parseMachineGuid('${r.stdout}');
    if (r.exitCode != 0 || id == null) {
      throw StateError('MachineGuid is not readable');
    }
    return id;
  }
}

/// The value from `reg query ... /v MachineGuid`, whose line reads
/// `MachineGuid    REG_SZ    <guid>` in every language of Windows.
String? parseMachineGuid(String output) {
  for (final line in const LineSplitter().convert(output)) {
    final m = RegExp(r'MachineGuid\s+REG_SZ\s+(\S+)').firstMatch(line);
    if (m != null) return m.group(1);
  }
  return null;
}

/// Makes sure that a restart cannot leave the machine without working names.
///
/// The resolver rule outlives the app and the tunnel, and a tunnel is not
/// started again by the system. So if the machine restarts while the VPN is up,
/// the rule would send every lookup to an address nothing answers. This
/// installs a task that runs once at start-up, before anyone signs in, and
/// takes the rule away.
///
/// The task is the system's and carries the whole of what it does. It used to run
/// a script from a file, which any program of the same person could rewrite, and
/// so have the system run whatever it liked.
class WindowsBootGuard {
  WindowsBootGuard({RunProcess? run, String? dataDir})
    : _run = run ?? runProcess,
      _dataDir = dataDir ?? machineFolder();

  static const taskName = 'awg-rotator cleanup';

  final RunProcess _run;
  final String _dataDir;

  Future<void> ensureInstalled() async {
    // schtasks takes at most 261 characters here. There are no double quotes in
    // the command, so nothing on the way has to be told about them.
    final windows = Platform.environment['SystemRoot'] ?? r'C:\Windows';
    final command =
        '$windows\\System32\\WindowsPowerShell\\v1.0\\powershell.exe '
        '-NoProfile -Command Get-DnsClientNrptRule|'
        "Where-Object{\$_.Comment-eq'${WindowsDnsGuard.marker}'}|"
        'Remove-DnsClientNrptRule -Force';
    final r = await _run('schtasks.exe', [
      '/Create',
      '/F',
      '/TN',
      taskName,
      '/SC',
      'ONSTART',
      '/RU',
      'SYSTEM',
      '/RL',
      'HIGHEST',
      '/TR',
      command,
    ]);
    if (r.exitCode != 0) {
      throw StateError(
        'the start-up task was not made: ${'${r.stderr}'.trim()}',
      );
    }
    // Versions before 1.4.8 kept the script here. The task no longer runs it.
    final old = File('$_dataDir\\cleanup.ps1');
    if (await old.exists()) await old.delete();
    // Last, so that a folder that cannot be closed does not cost the task.
    await protectFolder(_run, _dataDir);
  }
}
