import { prepareRuntime } from './prepare.mjs';

export default async function globalSetup() {
  await prepareRuntime();
}
