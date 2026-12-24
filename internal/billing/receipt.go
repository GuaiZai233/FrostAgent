package billing

import "fmt"

const welcomeGrantMessage = "🎉 首次对话赠送 100.00 片雪花！"

// FormatReceipt creates the standard consumption receipt string. When
// hideReceipt is set, only the standalone first-turn grant notice remains.
func FormatReceipt(actualMinor int64, promptTokens, completionTokens int, balanceMinor int64, welcomeGranted, hideReceipt bool) string {
	if hideReceipt {
		if welcomeGranted {
			return welcomeGrantMessage
		}
		return ""
	}
	receipt := fmt.Sprintf(
		"❄️ 本次消耗: %s 片雪花 (输入: %d, 输出: %d) | 剩余余额: %s 片",
		FormatSnowflakes(actualMinor),
		promptTokens,
		completionTokens,
		FormatSnowflakes(balanceMinor),
	)
	if welcomeGranted {
		return welcomeGrantMessage + "\n" + receipt
	}
	return receipt
}

// FormatInsufficientFundsMessage formats the polite error message when balance is insufficient.
func FormatInsufficientFundsMessage(balanceMinor int64) string {
	return fmt.Sprintf("计费失败：雪花余额不足（当前余额：%s 片），请联系管理员充值", FormatSnowflakes(balanceMinor))
}

// FormatBillingUnavailableMessage formats the error message when Alcyone service is unreachable.
func FormatBillingUnavailableMessage() string {
	return "计费失败：计费系统暂时不可用，请稍后重试"
}
