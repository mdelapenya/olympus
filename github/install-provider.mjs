import { copyFileSync, constants, chmodSync, mkdirSync, readFileSync, realpathSync, writeFileSync } from 'node:fs';
import { basename, dirname, isAbsolute, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { createPrivateKey } from 'node:crypto';
import { checkPrivateFile, validateConfig } from './provider.mjs';

const quote = value => "'" + value.replaceAll("'", "'\\''") + "'";

try {
  const [config, key, destination] = process.argv.slice(2);
  if (!config || !key || !destination || !isAbsolute(destination)) throw new Error();
  const configPath = realpathSync(config);
  const keyPath = realpathSync(key);
  checkPrivateFile(configPath);
  checkPrivateFile(keyPath);
  validateConfig(JSON.parse(readFileSync(configPath, 'utf8')));
  if (createPrivateKey(readFileSync(keyPath)).asymmetricKeyType !== 'rsa') throw new Error();

  // mkdir is exclusive. Never rewrite a provider that an active sandbox may use.
  const directory = join(realpathSync(dirname(destination)), basename(destination));
  mkdirSync(directory, { mode: 0o700 });
  const provider = join(directory, 'provider.mjs');
  const privateConfig = join(directory, 'config.json');
  const privateKey = join(directory, 'app.pem');
  for (const [source, target] of [
    [fileURLToPath(new URL('./provider.mjs', import.meta.url)), provider],
    [configPath, privateConfig],
    [keyPath, privateKey],
  ]) {
    copyFileSync(source, target, constants.COPYFILE_EXCL);
    chmodSync(target, 0o600);
    checkPrivateFile(target);
  }

  const launcher = join(directory, 'provider');
  const node = quote(realpathSync(process.execPath));
  const command = [node, quote(provider), quote(privateConfig), quote(privateKey)].join(' ');
  writeFileSync(launcher, '#!/bin/sh\nexec /usr/bin/env -i ' + command + '\n', { mode: 0o700, flag: 'wx' });
  checkPrivateFile(launcher);
  console.log(launcher);
} catch {
  console.error('Provider setup failed. Use private input files and a new private destination outside sandbox mounts.');
  process.exitCode = 1;
}
