import { getContext, setContext } from 'svelte';
import type { PrincipalInfo } from './generated/models';

export const ADMINISTRATOR = Symbol('msgvault:administrator');

/** Tells the components below whether the signed-in user is an administrator. */
export function provideAdministrator(principal: () => PrincipalInfo | undefined): void {
  setContext(ADMINISTRATOR, () => (principal()?.role ?? 'admin') === 'admin');
}

/**
 * Whether to show what the server gives to an administrator only. The server
 * decides on each request, so without a known role the answer is yes.
 */
export function administrator(): () => boolean {
  return getContext<(() => boolean) | undefined>(ADMINISTRATOR) ?? (() => true);
}
