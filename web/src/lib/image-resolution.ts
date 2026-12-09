export function isExtendedImageResolution(value: string): boolean {
  if (!/^[1-9]\d?K$/.test(value)) return false
  const tier = Number(value.slice(0, -1))
  return tier >= 5 && tier <= 32
}
