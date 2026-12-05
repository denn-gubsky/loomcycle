import { accessAcl } from "./access/acl";
import { accessUsers } from "./access/users";
import { accessTokens } from "./access/tokens";
import { accessCredentials } from "./access/credentials";
import { accessAccount } from "./access/account";
import { accessSignin } from "./access/signin";

// English for the access and accounts area (RFC HQ P8e), one file per part:
// the access-control console, the users page, operator tokens, credentials,
// the account page and the public sign-in pages. Every key starts "access.".
export const access = {
  ...accessAcl,
  ...accessUsers,
  ...accessTokens,
  ...accessCredentials,
  ...accessAccount,
  ...accessSignin,
} as const;
