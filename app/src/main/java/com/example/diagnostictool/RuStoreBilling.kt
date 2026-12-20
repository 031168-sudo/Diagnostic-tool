package com.example.diagnostictool

import android.content.Intent
import ru.rustore.sdk.pay.RuStorePayClient
import ru.rustore.sdk.pay.model.DeveloperPayload
import ru.rustore.sdk.pay.model.PreferredPurchaseType
import ru.rustore.sdk.pay.model.ProductId
import ru.rustore.sdk.pay.model.ProductPurchaseParams
import ru.rustore.sdk.pay.model.ProductPurchaseResult
import ru.rustore.sdk.pay.model.PurchaseAvailabilityResult
import ru.rustore.sdk.pay.model.RuStorePaymentException
import ru.rustore.sdk.pay.model.SdkTheme

data class StoreProduct(
    val productId: String,
    val title: String,
    val priceLabel: String,
    val description: String
)

object RuStoreBilling {
    val packProductId: String get() = BuildConfig.RUSTORE_PACK_PRODUCT
    val proProductId: String get() = BuildConfig.RUSTORE_PRO_PRODUCT

    fun proceedIntent(intent: Intent?) {
        if (intent == null) return
        try {
            RuStorePayClient.instance.getIntentInteractor().proceedIntent(intent, SdkTheme.LIGHT)
        } catch (_: Throwable) {
            // SDK not configured / RuStore absent — deeplink is simply ignored.
        }
    }

    fun loadProducts(onResult: (Result<List<StoreProduct>>) -> Unit) {
        try {
            val ids = listOf(ProductId(packProductId), ProductId(proProductId))
            RuStorePayClient.instance.getProductInteractor()
                .getProducts(ids)
                .addOnSuccessListener { products ->
                    onResult(Result.success(products.map { p ->
                        StoreProduct(
                            productId = p.productId.value,
                            title = p.title.value,
                            priceLabel = p.amountLabel.value,
                            description = p.description?.value ?: ""
                        )
                    }))
                }
                .addOnFailureListener { e -> onResult(Result.failure(e)) }
        } catch (e: Throwable) {
            onResult(Result.failure(e))
        }
    }

    fun checkAvailability(onResult: (Result<Boolean>) -> Unit) {
        try {
            RuStorePayClient.instance.getPurchaseInteractor()
                .getPurchaseAvailability()
                .addOnSuccessListener { result ->
                    onResult(Result.success(result is PurchaseAvailabilityResult.Available))
                }
                .addOnFailureListener { e -> onResult(Result.failure(e)) }
        } catch (e: Throwable) {
            onResult(Result.failure(e))
        }
    }

    fun buy(
        productId: String,
        accountId: String,
        onResult: (Result<ProductPurchaseResult>) -> Unit
    ) {
        try {
            val params = ProductPurchaseParams(
                productId = ProductId(productId),
                developerPayload = DeveloperPayload(accountId)
            )
            RuStorePayClient.instance.getPurchaseInteractor()
                .purchase(
                    params = params,
                    preferredPurchaseType = PreferredPurchaseType.ONE_STEP,
                    sdkTheme = SdkTheme.LIGHT
                )
                .addOnSuccessListener { result -> onResult(Result.success(result)) }
                .addOnFailureListener { e -> onResult(Result.failure(e)) }
        } catch (e: Throwable) {
            onResult(Result.failure(e))
        }
    }

    fun describeError(error: Throwable): String = when (error) {
        is RuStorePaymentException.ProductPurchaseCancelled -> "Оплата отменена"
        is RuStorePaymentException.ProductPurchaseException ->
            "Ошибка оплаты: ${error.message ?: "неизвестная ошибка"}"
        else -> "RuStore: ${error.message ?: error.javaClass.simpleName}"
    }
}
