import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { describe, expect, it } from "vitest";
import { OtpStepFields, PasswordStepFields } from "./LoginView";

// Password managers pick the field to fill by its name, id and autocomplete.
// The code field used to appear, unnamed and focused, beside the login and
// password, and a manager filled the login into it. The code step now shows
// the code field alone, named one-time-code.

const noop = () => {};

function inputs(html: string): string[] {
  // React writes some attribute names in camel case (autoComplete, readOnly).
  return (html.match(/<input[^>]*>/g) ?? []).map((i) => i.toLowerCase());
}

describe("password sign-in fields", () => {
  it("names the login and password fields for a password manager", () => {
    const html = renderToStaticMarkup(
      createElement(PasswordStepFields, { login: "", pw: "", onLogin: noop, onPw: noop, disabled: false }),
    );
    const [login, pw, ...rest] = inputs(html);
    expect(rest).toHaveLength(0);
    expect(login).toContain('name="username"');
    expect(login).toContain('autocomplete="username"');
    expect(pw).toContain('name="password"');
    expect(pw).toContain('type="password"');
    expect(pw).toContain('autocomplete="current-password"');
    expect(html).not.toContain("one-time-code");
  });

  it("shows the code field alone, named one-time-code, on the code step", () => {
    const html = renderToStaticMarkup(
      createElement(OtpStepFields, { login: "ana", otp: "", onOtp: noop, onRestart: noop, disabled: false }),
    );
    const visible = inputs(html).filter((i) => !/\shidden(=""|\s|>|\/)/.test(i));
    expect(visible).toHaveLength(1);
    const [code] = visible;
    expect(code).toContain('id="one-time-code"');
    expect(code).toContain('name="one-time-code"');
    expect(code).toContain('autocomplete="one-time-code"');
    // A recovery code has letters, so the field must not be numeric-only.
    expect(code).not.toContain("inputmode");
    expect(html).not.toContain('type="password"');
  });

  it("says neither recovery nor backup on or beside the code field", () => {
    // Bitwarden drops a field from its one-time-code candidates when the
    // field's label, placeholder or sibling text holds either word.
    const html = renderToStaticMarkup(
      createElement(OtpStepFields, { login: "ana", otp: "", onOtp: noop, onRestart: noop, disabled: false }),
    );
    expect(html.toLowerCase()).not.toMatch(/recovery|backup/);
  });

  it("keeps the login on the code step in a hidden username field", () => {
    const html = renderToStaticMarkup(
      createElement(OtpStepFields, { login: "ana", otp: "", onOtp: noop, onRestart: noop, disabled: false }),
    );
    const hidden = inputs(html).filter((i) => /\shidden/.test(i));
    expect(hidden).toHaveLength(1);
    expect(hidden[0]).toContain('name="username"');
    expect(hidden[0]).toContain('autocomplete="username"');
    expect(hidden[0]).toContain('value="ana"');
  });
});
