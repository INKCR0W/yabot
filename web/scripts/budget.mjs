const verifyBudgetBytes = 12 * 1024;

export function assertVerifyBudget(sizes) {
  const total = sizes.reduce((sum, size) => sum + size, 0);
  if (total > verifyBudgetBytes) {
    throw new Error(`Verify JS is ${total} bytes Brotli, above the ${verifyBudgetBytes}-byte budget.`);
  }
  return total;
}
