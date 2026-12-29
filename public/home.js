import { bindXLinkForm, fitLinkInput } from './x-link.js';

const form = document.getElementById('go-form');
const input = document.getElementById('go-input');
const mobile = matchMedia('(max-width: 640px)');
const fit = () => fitLinkInput(input, mobile.matches ? innerHeight * 0.45 : 180);
bindXLinkForm(form, input, document.getElementById('go-error'), fit);
window.addEventListener('resize', fit);
fit();
