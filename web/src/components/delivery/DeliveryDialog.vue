<script setup lang="ts">
import { onMounted, onBeforeUnmount, ref, useId } from "vue";
import { useDeliveryText } from "./text";
defineProps<{ title: string; busy: boolean; error?: string }>();
defineEmits<{ close: [] }>();
const { t } = useDeliveryText();
const el = ref<HTMLDialogElement>();
const heading = useId();
onMounted(() => el.value?.showModal());
onBeforeUnmount(() => el.value?.close());
</script>
<template>
  <dialog
    ref="el"
    class="dl dl-dialog"
    :aria-labelledby="heading"
    @cancel.prevent="!busy && $emit('close')"
  >
    <header>
      <h2 :id="heading">{{ title }}</h2>
      <button
        type="button"
        :aria-label="t('close')"
        :disabled="busy"
        @click="$emit('close')"
      >
        ×
      </button>
    </header>
    <div class="dl-body"><slot /></div>
    <p v-if="error" role="alert">{{ error }}</p>
    <footer v-if="$slots.actions"><slot name="actions" /></footer>
  </dialog>
</template>
<style src="./delivery.css"></style>
