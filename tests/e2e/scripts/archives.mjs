import { gzipSync } from 'node:zlib';

function octal(value, length) {
  const text = Math.max(0, value).toString(8).padStart(length - 1, '0');
  if (text.length > length - 1) throw new Error(`tar numeric field overflow: ${value}`);
  return `${text}\0`;
}

function tarHeader(name, size, mode = 0o600) {
  const header = Buffer.alloc(512);
  const normalized = name.replaceAll('\\', '/').replace(/^\.\//, '');
  if (normalized.length > 100 || normalized.startsWith('/') || normalized.split('/').includes('..')) {
    throw new Error(`unsafe or unsupported tar path: ${name}`);
  }
  header.write(normalized, 0, 100, 'utf8');
  header.write(octal(mode, 8), 100, 8, 'ascii');
  header.write(octal(0, 8), 108, 8, 'ascii');
  header.write(octal(0, 8), 116, 8, 'ascii');
  header.write(octal(size, 12), 124, 12, 'ascii');
  header.write(octal(0, 12), 136, 12, 'ascii');
  header.fill(0x20, 148, 156);
  header.write('0', 156, 1, 'ascii');
  header.write('ustar\0', 257, 6, 'ascii');
  header.write('00', 263, 2, 'ascii');
  const checksum = header.reduce((sum, byte) => sum + byte, 0);
  header.write(`${checksum.toString(8).padStart(6, '0')}\0 `, 148, 8, 'ascii');
  return header;
}

/** Create a deterministic ustar archive without relying on a host tar tool. */
export function tarGz(files) {
  const chunks = [];
  for (const file of files) {
    const data = Buffer.isBuffer(file.data) ? file.data : Buffer.from(file.data);
    chunks.push(tarHeader(file.name, data.length, file.mode ?? 0o600), data);
    const padding = (512 - (data.length % 512)) % 512;
    if (padding) chunks.push(Buffer.alloc(padding));
  }
  chunks.push(Buffer.alloc(1024));
  return gzipSync(Buffer.concat(chunks), { level: 9, mtime: 0 });
}

const crcTable = Array.from({ length: 256 }, (_, value) => {
  let crc = value;
  for (let bit = 0; bit < 8; bit += 1) crc = (crc & 1) ? (0xedb88320 ^ (crc >>> 1)) : (crc >>> 1);
  return crc >>> 0;
});

function crc32(data) {
  let crc = 0xffffffff;
  for (const byte of data) crc = crcTable[(crc ^ byte) & 0xff] ^ (crc >>> 8);
  return (crc ^ 0xffffffff) >>> 0;
}

function zipHeader(signature, fields) {
  const buffer = Buffer.alloc(4 + fields.slice(1).reduce((sum, field) => sum + field[1], 0));
  buffer.writeUInt32LE(signature, 0);
  let offset = 4;
  for (const [value, size] of fields.slice(1)) {
    if (size === 2) buffer.writeUInt16LE(value, offset);
    else if (size === 4) buffer.writeUInt32LE(value >>> 0, offset);
    else throw new Error(`unsupported zip field width ${size}`);
    offset += size;
  }
  return buffer;
}

/** Create a deterministic stored (uncompressed) ZIP for Windows installers. */
export function zip(files) {
  const localParts = [];
  const centralParts = [];
  let offset = 0;
  for (const file of files) {
    const name = Buffer.from(file.name.replaceAll('\\', '/'), 'utf8');
    const data = Buffer.isBuffer(file.data) ? file.data : Buffer.from(file.data);
    if (name.length > 0xffff || data.length > 0xffffffff) throw new Error(`ZIP entry too large: ${file.name}`);
    const crc = crc32(data);
    const local = zipHeader(0x04034b50, [
      ['signature', 4], [20, 2], [0x0800, 2], [0, 2], [0, 2], [0x21, 2],
      [crc, 4], [data.length, 4], [data.length, 4], [name.length, 2], [0, 2]
    ]);
    const localHeader = Buffer.concat([local, name]);
    localParts.push(localHeader, data);
    const externalAttributes = ((file.mode ?? 0o600) & 0xffff) << 16;
    const central = zipHeader(0x02014b50, [
      ['signature', 4], [20, 2], [20, 2], [0x0800, 2], [0, 2], [0, 2], [0x21, 2],
      [crc, 4], [data.length, 4], [data.length, 4], [name.length, 2], [0, 2], [0, 2],
      [0, 2], [0, 2], [externalAttributes, 4], [offset, 4]
    ]);
    centralParts.push(Buffer.concat([central, name]));
    offset += localHeader.length + data.length;
  }
  const centralDirectory = Buffer.concat(centralParts);
  const end = zipHeader(0x06054b50, [
    ['signature', 4], [0, 2], [0, 2], [files.length, 2], [files.length, 2],
    [centralDirectory.length, 4], [offset, 4], [0, 2]
  ]);
  return Buffer.concat([...localParts, centralDirectory, end]);
}
