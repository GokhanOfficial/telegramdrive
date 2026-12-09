import { describe, expect, it } from "vitest";
import { parseChannelId } from "./channel";

describe("parseChannelId", () => {
  it("accepts bare IDs and the Bot API -100 form", () => {
    expect(parseChannelId("1234567890")).toBe(1234567890);
    expect(parseChannelId(" -1001234567890 ")).toBe(1234567890);
  });
  it("rejects junk, zero and unsafe integers", () => {
    expect(parseChannelId("")).toBeNull();
    expect(parseChannelId("@mychannel")).toBeNull();
    expect(parseChannelId("0")).toBeNull();
    expect(parseChannelId("99999999999999999999")).toBeNull();
  });
});
