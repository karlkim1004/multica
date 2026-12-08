import { describe, expect, it } from "vitest";
import { NextRequest } from "next/server";
import { proxy } from "./proxy";

function request(
  pathname: string,
  cookie = "",
  host = "aido.nexai.co.kr",
) {
  return new NextRequest(`https://${host}${pathname}`, {
    headers: {
      accept: "text/html",
      host,
      ...(cookie ? { cookie } : {}),
    },
  });
}

describe("proxy legacy workspace routes", () => {
  it.each(["/dashboard", "/usage", "/chat"])(
    "redirects logged-out %s requests to login instead of 404",
    (pathname) => {
      const res = proxy(request(pathname));

      expect(res.status).toBe(307);
      expect(res.headers.get("location")).toBe(
        `https://aido.nexai.co.kr/login`,
      );
    },
  );

  it.each([
    ["/dashboard", "/nexai/dashboard"],
    ["/usage", "/nexai/usage"],
    ["/chat", "/nexai/issues"],
  ])("redirects logged-in %s requests to %s", (pathname, target) => {
    const res = proxy(
      request(pathname, "multica_logged_in=1; last_workspace_slug=nexai"),
    );

    expect(res.status).toBe(307);
    expect(res.headers.get("location")).toBe(
      `https://aido.nexai.co.kr${target}`,
    );
  });
});

describe("NexAI marketing host redirects", () => {
  it.each(["multica.nexai.co.kr", "nexai-server-1.tail96baca.ts.net"])(
    "redirects logged-out root on %s to the NexAI homepage",
    (host) => {
      const res = proxy(request("/", "", host));

      expect(res.status).toBe(307);
      expect(res.headers.get("location")).toBe("https://nexai.co.kr/");
    },
  );

  it("lets /login through on the new server host", () => {
    const res = proxy(request("/login", "", "nexai-server-1.tail96baca.ts.net"));

    expect(res.status).toBe(200);
    expect(res.headers.get("location")).toBeNull();
  });

  it("keeps logged-in users on their workspace on the new server host", () => {
    const res = proxy(
      request(
        "/",
        "multica_logged_in=1; last_workspace_slug=nexai",
        "nexai-server-1.tail96baca.ts.net",
      ),
    );

    expect(res.status).toBe(307);
    expect(res.headers.get("location")).toBe(
      "https://nexai-server-1.tail96baca.ts.net/nexai/issues",
    );
  });
});
