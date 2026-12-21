import { execFile } from 'node:child_process';
import { promisify } from 'node:util';

// Match the client side of this exact connection. The server side will
// always belong to us, even for requests made by a different local user.
export async function sameLogin(socket, inspect = promisify(execFile)) {
  const { localPort, remotePort, localAddress, remoteAddress } = socket;
  if (localAddress !== '127.0.0.1' || remoteAddress !== localAddress || !remotePort || !localPort) {
    return false;
  }
  try {
    const { stdout } = await inspect(
      '/usr/sbin/lsof',
      ['-nP', '-a', '-u', String(process.getuid()), '-iTCP:' + localPort, '-sTCP:ESTABLISHED', '-Fn'],
      { timeout: 2000 },
    );
    const client = 'n127.0.0.1:' + remotePort + '->127.0.0.1:' + localPort;
    return !socket.destroyed && stdout.split('\n').includes(client);
  } catch {
    return false;
  }
}
