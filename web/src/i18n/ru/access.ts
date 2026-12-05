import type { Translations } from "@loomcycle/i18n/catalog";
import type { access as en } from "../en/access";
import { accessAcl } from "./access/acl";
import { accessUsers } from "./access/users";
import { accessTokens } from "./access/tokens";
import { accessCredentials } from "./access/credentials";
import { accessAccount } from "./access/account";
import { accessSignin } from "./access/signin";

export const access: Translations<typeof en> = {
  ...accessAcl,
  ...accessUsers,
  ...accessTokens,
  ...accessCredentials,
  ...accessAccount,
  ...accessSignin,
};
