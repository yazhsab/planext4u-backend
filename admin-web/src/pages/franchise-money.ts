const maximumMinor = 9_007_199_254_740_991n;

export function moneyToMinor(value: string): number {
  if (!/^\d{1,14}(\.\d{1,2})?$/.test(value)) {
    throw new Error("Enter an amount with at most two decimal places.");
  }
  const [whole = "0", fraction = ""] = value.split(".");
  const amount = BigInt(whole) * 100n + BigInt(fraction.padEnd(2, "0"));
  if (amount > maximumMinor) throw new Error("Amount is too large.");
  return Number(amount);
}

export function minorToInput(value: number): string {
  const amount = BigInt(value);
  return `${String(amount / 100n)}.${String(amount % 100n).padStart(2, "0")}`;
}

export function franchiseMoney(value: number | bigint, currency = "INR"): string {
  const amount = BigInt(value);
  const absolute = amount < 0n ? -amount : amount;
  const fraction = String(absolute % 100n).padStart(2, "0");
  const parts = new Intl.NumberFormat("en-IN", {
    style: "currency", currency, minimumFractionDigits: 2, maximumFractionDigits: 2,
  }).formatToParts(absolute / 100n);
  const formatted = parts.map(part => part.type === "fraction" ? fraction : part.value).join("");
  return amount < 0n ? `-${formatted}` : formatted;
}
